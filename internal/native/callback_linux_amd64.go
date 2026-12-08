//go:build linux && amd64

package native

import "reflect"

// native → Go 回调的 spike 验证（2026-12-02）。
//
// 为什么必须验这条：M1 的 print、M4 的分配 helper 都要求生成代码
// 能调用 Go 侧的运行时函数。路线是两段跳：生成代码 CALL 一个
// Go 汇编跳板（callback_amd64.s），跳板再 CALL 真正的 Go 函数。
// 跳板这一段由 Go 汇编器保证与 Go 内部 ABI 对齐（参数寄存器、
// 栈检查都由被调函数的序言处理），生成代码只需要守住对外约定：
// 参数进 XMM0、结果回 XMM0，其余寄存器按 caller-saved 处理。
//
// 这里的 double 只是验证用的最小 helper：M1 会把它换成真正的
// helper 表（print、分配、错误上报），机制不变。

var doubleCalls int

//go:noinline
func doubleGo(x float64) float64 {
	doubleCalls++
	return x * 2
}

// doubleStub 是汇编跳板（见 callback_amd64.s）。
func doubleStub()

// DoubleHelperAddr 返回回调跳板的代码入口地址，供生成代码 CALL。
// reflect.Value.Pointer() 对函数返回的就是代码入口（已用
// runtime.FuncForPC 核对：Pointer() == doubleStub 的 Entry）。
// 注意不要再解引用它——解引用读到的是指令字节本身，
// spike 第一版就栽在这里（把 55 48 89 e5… 当地址跳过去崩溃）。
func DoubleHelperAddr() uintptr {
	return reflect.ValueOf(doubleStub).Pointer()
}

// DoubleCalls 返回 doubleGo 被回调的次数（测试断言用）。
func DoubleCalls() int { return doubleCalls }
