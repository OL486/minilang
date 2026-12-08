//go:build linux && amd64

// Plan 9 汇编跳板：从 Go 跳进 mmap 里的机器码，再按约定接回返回值。
//
// 这是整个原生代码生成项目最需要先验证的衔接点（见
// docs/06-native-codegen.md 的 spike 记录）：
//   - Go 汇编用 FP 偏移取参数，与 Go 内部的寄存器 ABI 无关，
//     汇编器负责把参数挪到 FP 位置，所以这里不需要懂 ABIInternal 的细节。
//   - 机器码一侧只认 System V AMD64 约定：整数参数 RDI、结果 RAX；
//     浮点参数 XMM0、结果 XMM0。跳板就是两种约定之间的翻译层。
//   - NOSPLIT：跳板本身不调 Go 函数、不需要栈增长检查；机器码在
//     当前 goroutine 栈上运行，它用多少栈由生成代码负责（M3 递归
//     深度问题在那里算，spike 不碰）。
//
// 栈对齐（spike 实测，2026-12-02）：机器码入口处 RSP ≡ 0 (mod 16)，
// 比 System V 的函数入口状态（≡ 8）差 8 字节——Go 的汇编入口 SP
// 本身 16 对齐，CALL 压入的返回地址落在对齐位置之下。结论：
// minilang 的 native ABI 自定为「入口 RSP 16 对齐」，生成代码开帧
// 用 16 的倍数调整 rsp 即可保持对齐；native 调 native 时双方都是
// 生成代码，约定自洽即可，不需要向 SysV 对齐。这一条有专门的
// 测试（TestNativeStackAlignment）钉住：按 SysV 假设 sub $8 的
// 第一版实测 #GP 崩溃，sub $16 后通过。

#include "textflag.h"

// func callInt(ptr unsafe.Pointer, arg int64) int64
TEXT ·callInt(SB), NOSPLIT, $0-24
	MOVQ ptr+0(FP), AX
	MOVQ arg+8(FP), DI
	CALL AX
	MOVQ AX, ret+16(FP)
	RET

// func callFloat(ptr unsafe.Pointer, arg float64) float64
TEXT ·callFloat(SB), NOSPLIT, $0-24
	MOVQ ptr+0(FP), AX
	MOVSD arg+8(FP), X0
	CALL AX
	MOVSD X0, ret+16(FP)
	RET
