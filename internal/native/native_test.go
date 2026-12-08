//go:build linux && amd64

package native_test

import (
	"testing"

	"github.com/OL486/minilang/internal/codegen"
	"github.com/OL486/minilang/internal/native"
)

// spike 的验收测试：每一条对应 docs/06-native-codegen.md 里
// 「路线成立」的判据。任何一条挂掉，都说明 Plan 9 跳板路线要重估。

func load(t *testing.T, b *codegen.Buffer) *native.Func {
	t.Helper()
	code, err := b.Bytes()
	if err != nil {
		t.Fatalf("编码失败：%v", err)
	}
	fn, err := native.Load(code)
	if err != nil {
		t.Fatalf("装入失败：%v", err)
	}
	t.Cleanup(func() { fn.Close() })
	return fn
}

// 判据 1：最短路径——跳进去、算、返回。mov rax,rdi; add rax,42; ret
func TestNativeAdd42(t *testing.T) {
	b := codegen.NewBuffer()
	b.MovRaxRdi()
	b.AddRaxImm8(42)
	b.Ret()
	fn := load(t, b)
	for _, in := range []int64{0, 1, -42, 1000000} {
		got, err := fn.CallInt(in)
		if err != nil {
			t.Fatalf("CallInt(%d) 出错：%v", in, err)
		}
		if want := in + 42; got != want {
			t.Errorf("CallInt(%d) = %d, 期望 %d", in, got, want)
		}
	}
}

// 判据 2：浮点走 XMM0——minilang 的 number 是 float64，
// 这条通了，M1 的算术翻译才有地基。addsd xmm0,xmm0; ret
func TestNativeDoubleFloat(t *testing.T) {
	b := codegen.NewBuffer()
	b.AddsdXmm0Xmm0()
	b.Ret()
	fn := load(t, b)
	for _, in := range []float64{0, 1.5, -2.25, 1e300} {
		got, err := fn.CallFloat(in)
		if err != nil {
			t.Fatalf("CallFloat(%v) 出错：%v", in, err)
		}
		if want := in + in; got != want {
			t.Errorf("CallFloat(%v) = %v, 期望 %v", in, got, want)
		}
	}
}

// 判据 3：控制流 + rel32 回填——循环求和 1..n。
// 前向跳转（jg 到 done）与后向跳转（jmp 回 loop）都覆盖。
func TestNativeLoopSum(t *testing.T) {
	b := codegen.NewBuffer()
	loop := b.Label()
	done := b.Label()
	b.XorEaxEax()    // rax = 0（累加器）
	b.MovEcxImm32(1) // rcx = 1（计数器）
	b.Bind(loop)
	b.CmpRcxRdi() // cmp rcx, rdi
	b.Jg(done)    // rcx > n 时结束
	b.AddRaxRcx() // rax += rcx
	b.IncRcx()    // rcx++
	b.Jmp(loop)
	b.Bind(done)
	b.Ret()
	fn := load(t, b)
	for _, n := range []int64{0, 1, 10, 100, 100000} {
		got, err := fn.CallInt(n)
		if err != nil {
			t.Fatalf("CallInt(%d) 出错：%v", n, err)
		}
		if want := n * (n + 1) / 2; got != want {
			t.Errorf("sum(1..%d) = %d, 期望 %d", n, got, want)
		}
	}
}

// 判据 4：native 调 native——call rel32 + 嵌套 ret。
// 这是 M3 函数调用（OpCall 翻译）的地基：调用约定在机器码内部自洽。
// main: call helper; add rax,1; ret   helper: mov rax,rdi; add rax,rax; ret
func TestNativeCallNative(t *testing.T) {
	b := codegen.NewBuffer()
	helper := b.Label()
	b.Call(helper)
	b.AddRaxImm8(1)
	b.Ret()
	b.Bind(helper)
	b.MovRaxRdi()
	b.AddRaxRax()
	b.Ret()
	fn := load(t, b)
	for _, in := range []int64{0, 20, -3} {
		got, err := fn.CallInt(in)
		if err != nil {
			t.Fatalf("CallInt(%d) 出错：%v", in, err)
		}
		if want := 2*in + 1; got != want {
			t.Errorf("CallInt(%d) = %d, 期望 %d", in, got, want)
		}
	}
}

// 判据 5：栈对齐——spike（2026-12-02）曾实测入口 RSP ≡ 0 (mod 16)，
// 但 M1 把本测试改成外部测试包后同一代码段错误：入口对齐取决于
// Go 调用链的帧奇偶，spike 的二进制度量到 ≡ 0、M1 的二进制度量到
// ≡ 8，两种都真实发生过。结论修正为：入口对齐不保证，生成代码
// 不得假设；需要对齐时显式建立（保存 rsp → sub 16 → and -16 →
// 用完恢复）。M1 的生成代码不用对齐 SSE（movsd/movq 不要求对齐），
// 所以不受入口对齐影响；本测试验证显式对齐序列本身可用。
func TestNativeStackAlignment(t *testing.T) {
	b := codegen.NewBuffer()
	b.MovRaxRsp()
	b.SubRspImm8(16)
	b.AndRspImm8(-16)
	b.MovapsStoreRspXmm0()
	b.AddsdXmm0Xmm0()
	b.MovRspRax()
	b.Ret()
	fn := load(t, b)
	got, err := fn.CallFloat(21)
	if err != nil {
		t.Fatalf("CallFloat 出错：%v", err)
	}
	if got != 42 {
		t.Errorf("CallFloat(21) = %v, 期望 42", got)
	}
}

// 判据 6：native → Go 回调——生成代码 CALL 汇编跳板、跳板 CALL
// Go 函数。M1 的 print 与 M4 的分配 helper 都走这条路。
// mov rax, stub; call rax; ret（XMM0 参数透传，doubleGo 返回 2x）
func TestNativeCallbackToGo(t *testing.T) {
	before := native.DoubleCalls()
	b := codegen.NewBuffer()
	b.MovRaxImm64(uint64(native.DoubleHelperAddr()))
	b.CallRax()
	b.Ret()
	fn := load(t, b)
	got, err := fn.CallFloat(21)
	if err != nil {
		t.Fatalf("CallFloat 出错：%v", err)
	}
	if got != 42 {
		t.Errorf("回调 double(21) = %v, 期望 42", got)
	}
	if native.DoubleCalls() != before+1 {
		t.Errorf("doubleGo 被回调 %d 次, 期望 1 次", native.DoubleCalls()-before)
	}
}

// 判据 7：错误路径——空代码装入时报错；关闭后调用报错，不崩溃。
func TestNativeErrors(t *testing.T) {
	if _, err := native.Load(nil); err == nil {
		t.Error("native.Load(nil) 应报错")
	}
	b := codegen.NewBuffer()
	b.Ret()
	fn := load(t, b)
	if err := fn.Close(); err != nil {
		t.Fatalf("Close 出错：%v", err)
	}
	if _, err := fn.CallInt(1); err == nil {
		t.Error("Close 后 CallInt 应报错")
	}
	if err := fn.Close(); err != nil {
		t.Errorf("重复 Close 应无错，得到：%v", err)
	}
}
