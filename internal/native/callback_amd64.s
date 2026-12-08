//go:build linux && amd64

#include "textflag.h"

// native → Go 回调跳板：生成代码 CALL 到这里，再由这里 CALL Go 函数。
//
// 关键细节（spike 实测踩坑，2026-12-02）：汇编里 CALL 一个 Go 函数
// 走的是它的 ABI0 包装器，参数和返回值都在栈上（参数在 0(SP)、
// 结果在 8(SP)），不是寄存器。第一版跳板用 $0 帧直接 CALL，
// 包装器把结果写到了它以为的参数区——正好压在生成代码的返回
// 地址槽上，RET 直接跳进野地址崩溃。正确做法是给跳板留出
// 参数帧：先把 XMM0 的参数落到 0(SP)，CALL 后从 8(SP) 取结果
// 回 XMM0。生成代码一侧的约定不变：参数进 XMM0、结果回 XMM0，
// 其余寄存器按 caller-saved 处理。
//
// 另外：reflect 取到的是本函数的 ABIInternal 包装器入口，包装器
// 会转调到这里并在返回后重载 R14（g 寄存器）——生成代码不用
// 管 g，但必须知道调用后 R14 仍有效、其余 caller-saved 全被踩。
//
// NOSPLIT 的前提：doubleGo 是叶子函数且不触发栈增长。M1 的真
// helper（print 要写 io.Writer、分配要走 GC）不能再用 NOSPLIT
// 假设——届时跳板要改成可增长栈的普通帧，spike 阶段先把
// 「能不能调通」验掉，栈策略在 M1 设计里定（见 docs/06）。

// func doubleStub()
TEXT ·doubleStub(SB), NOSPLIT, $16-0
	MOVSD X0, 0(SP)
	CALL ·doubleGo(SB)
	MOVSD 8(SP), X0
	RET
