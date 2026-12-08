// Package codegen 是 minilang 原生代码生成的编码层：
// 把 x86-64 指令编码成字节，并处理跳转目标的回填。
//
// spike 阶段（2026-12-02）只做编码器骨架 + 测试需要的指令子集，
// 验证「编码 → 装入 → 执行」整条链。Chunk → 机器码的翻译层
// （栈式翻译、每条字节码对应一段机器码）是 M1 的事，见
// docs/06-native-codegen.md。
//
// 设计取舍：不做通用汇编器。每条用到的指令写一个具名 Emit 方法，
// 字节序列与 Intel 手册对照写在注释里——指令集小、每条都可人工核对，
// 出错时能直接对着 --dump-asm 的注释查。跳转统一用 rel32（哪怕
// rel8 够用）：编码规则只有一套，回填逻辑只有一处，代码体积的
// 代价在教学项目里不值一提。
package codegen

import (
	"encoding/binary"
	"fmt"
	"strings"
)

// Buffer 累积机器码字节，并管理标签与待回填的跳转。
type Buffer struct {
	code    []byte
	labels  map[int]int // 标签号 → 已绑定的代码偏移
	nextLbl int
	patches []patch   // 待回填的 rel32 位置
	lines   []asmLine // --dump-asm 的注释行（Mark 登记）
}

type patch struct {
	at    int // rel32 字段在 code 中的偏移
	label int // 目标标签号
}

// NewBuffer 返回一个空的编码缓冲。
func NewBuffer() *Buffer {
	return &Buffer{labels: make(map[int]int)}
}

// Pos 返回当前已编码的字节数（下一条指令的偏移）。
func (b *Buffer) Pos() int { return len(b.code) }

// Emit 追加原始字节。具名指令方法都建在它上面；
// 直接调用 Emit 只用于测试里拼手写序列。
func (b *Buffer) Emit(bs ...byte) {
	b.code = append(b.code, bs...)
}

// Label 申请一个新标签号。标签必须在使用前或使用后用 Bind 绑定到
// 某个代码位置；Bytes() 时仍未绑定的标签会报错。
func (b *Buffer) Label() int {
	b.nextLbl++
	return b.nextLbl
}

// Bind 把标签绑定到当前位置（下一条指令的偏移）。
func (b *Buffer) Bind(label int) {
	b.labels[label] = len(b.code)
}

// rel32 追加一个 4 字节相对偏移占位，并登记回填。
// 偏移的语义与 x86 一致：目标地址 − 下一条指令地址。
func (b *Buffer) rel32(label int) {
	b.patches = append(b.patches, patch{at: len(b.code), label: label})
	b.code = append(b.code, 0, 0, 0, 0)
}

// Bytes 回填全部跳转并返回机器码。标签未绑定时返回错误——
// 跳转目标算错是生成代码最常见的崩溃源，必须在编码期挡住，
// 不能把零偏移（跳到下一条指令）静默放行。
func (b *Buffer) Bytes() ([]byte, error) {
	out := make([]byte, len(b.code))
	copy(out, b.code)
	for _, p := range b.patches {
		target, ok := b.labels[p.label]
		if !ok {
			return nil, fmt.Errorf("codegen: 标签 %d 未绑定", p.label)
		}
		rel := int32(target - (p.at + 4))
		binary.LittleEndian.PutUint32(out[p.at:], uint32(rel))
	}
	return out, nil
}

// ---- 具名指令（spike 子集；M1 按字节码翻译的需要扩充）----

// Ret: C3
func (b *Buffer) Ret() { b.Emit(0xC3) }

// MovRaxRdi: 48 89 F8 —— mov rax, rdi
func (b *Buffer) MovRaxRdi() { b.Emit(0x48, 0x89, 0xF8) }

// AddRaxRax: 48 01 C0 —— add rax, rax
func (b *Buffer) AddRaxRax() { b.Emit(0x48, 0x01, 0xC0) }

// AddRaxRcx: 48 01 C8 —— add rax, rcx
func (b *Buffer) AddRaxRcx() { b.Emit(0x48, 0x01, 0xC8) }

// AddRaxImm8: 48 83 C0 ib —— add rax, imm8（符号扩展）
func (b *Buffer) AddRaxImm8(v int8) { b.Emit(0x48, 0x83, 0xC0, byte(v)) }

// XorEaxEax: 31 C0 —— xor eax, eax（清零 rax 的惯用编码）
func (b *Buffer) XorEaxEax() { b.Emit(0x31, 0xC0) }

// MovEcxImm32: B9 id —— mov ecx, imm32
func (b *Buffer) MovEcxImm32(v uint32) {
	b.Emit(0xB9)
	var tmp [4]byte
	binary.LittleEndian.PutUint32(tmp[:], v)
	b.Emit(tmp[:]...)
}

// CmpRcxRdi: 48 39 F9 —— cmp rcx, rdi
func (b *Buffer) CmpRcxRdi() { b.Emit(0x48, 0x39, 0xF9) }

// IncRcx: 48 FF C1 —— inc rcx
func (b *Buffer) IncRcx() { b.Emit(0x48, 0xFF, 0xC1) }

// Jmp: E9 rel32
func (b *Buffer) Jmp(label int) {
	b.Emit(0xE9)
	b.rel32(label)
}

// Jg: 0F 8F rel32 —— 有符号大于时跳转（配合 CmpRcxRdi 用）
func (b *Buffer) Jg(label int) {
	b.Emit(0x0F, 0x8F)
	b.rel32(label)
}

// Call: E8 rel32 —— 调用同一段机器码内的标签（native 调 native）
func (b *Buffer) Call(label int) {
	b.Emit(0xE8)
	b.rel32(label)
}

// MovRaxImm64: 48 B8 imm64 —— mov rax, imm64（把 helper 地址装进 rax）
func (b *Buffer) MovRaxImm64(v uint64) {
	b.Emit(0x48, 0xB8)
	var tmp [8]byte
	binary.LittleEndian.PutUint64(tmp[:], v)
	b.Emit(tmp[:]...)
}

// CallRax: FF D0 —— call rax（调用寄存器里的地址，如 Go helper 跳板）
func (b *Buffer) CallRax() { b.Emit(0xFF, 0xD0) }

// AddsdXmm0Xmm0: F2 0F 58 C0 —— addsd xmm0, xmm0（float64 自加）
func (b *Buffer) AddsdXmm0Xmm0() { b.Emit(0xF2, 0x0F, 0x58, 0xC0) }

// SubRspImm8: 48 83 EC ib —— sub rsp, imm8
func (b *Buffer) SubRspImm8(v int8) { b.Emit(0x48, 0x83, 0xEC, byte(v)) }

// AddRspImm8: 48 83 C4 ib —— add rsp, imm8
func (b *Buffer) AddRspImm8(v int8) { b.Emit(0x48, 0x83, 0xC4, byte(v)) }

// MovapsStoreRspXmm0: 0F 29 04 24 —— movaps [rsp], xmm0
// 要求 rsp 16 字节对齐，对齐不对直接 #GP 崩溃——
// spike 用它验证跳板交付的栈对齐状态。
func (b *Buffer) MovapsStoreRspXmm0() { b.Emit(0x0F, 0x29, 0x04, 0x24) }

// ---- M1 扩充（2026-12-03）：Chunk 翻译需要的指令 ----
//
// M1 的生成代码约定：RBX 恒指向运行上下文（ctx），所有值槽与
// 上下文字段都用 [rbx+disp32] 寻址，所以这一组指令全部是
// mod=10（disp32）、rm=011（rbx）的 ModRM 形态，disp32 小端。

// disp32 追加一个 32 位位移。
func (b *Buffer) disp32(d int32) {
	var tmp [4]byte
	binary.LittleEndian.PutUint32(tmp[:], uint32(d))
	b.Emit(tmp[:]...)
}

// PushRbp: 55 —— push rbp
func (b *Buffer) PushRbp() { b.Emit(0x55) }

// PushRbx: 53 —— push rbx
func (b *Buffer) PushRbx() { b.Emit(0x53) }

// PushR12: 41 54 —— push r12
func (b *Buffer) PushR12() { b.Emit(0x41, 0x54) }

// PushR13: 41 55 —— push r13
func (b *Buffer) PushR13() { b.Emit(0x41, 0x55) }

// PushR14: 41 56 —— push r14
func (b *Buffer) PushR14() { b.Emit(0x41, 0x56) }

// PushR15: 41 57 —— push r15
func (b *Buffer) PushR15() { b.Emit(0x41, 0x57) }

// PopR15: 41 5F —— pop r15
func (b *Buffer) PopR15() { b.Emit(0x41, 0x5F) }

// PopR14: 41 5E —— pop r14
func (b *Buffer) PopR14() { b.Emit(0x41, 0x5E) }

// PopR13: 41 5D —— pop r13
func (b *Buffer) PopR13() { b.Emit(0x41, 0x5D) }

// PopR12: 41 5C —— pop r12
func (b *Buffer) PopR12() { b.Emit(0x41, 0x5C) }

// PopRbx: 5B —— pop rbx
func (b *Buffer) PopRbx() { b.Emit(0x5B) }

// PopRbp: 5D —— pop rbp
func (b *Buffer) PopRbp() { b.Emit(0x5D) }

// SubRspImm32: 48 81 EC id —— sub rsp, imm32
func (b *Buffer) SubRspImm32(v int32) {
	b.Emit(0x48, 0x81, 0xEC)
	b.disp32(v)
}

// AddRspImm32: 48 81 C4 id —— add rsp, imm32
func (b *Buffer) AddRspImm32(v int32) {
	b.Emit(0x48, 0x81, 0xC4)
	b.disp32(v)
}

// MovRbxRdi: 48 89 FB —— mov rbx, rdi（把 ctx 指针钉在 rbx）
func (b *Buffer) MovRbxRdi() { b.Emit(0x48, 0x89, 0xFB) }

// MovRaxRsp: 48 89 E0 —— mov rax, rsp（显式对齐前保存 rsp）
func (b *Buffer) MovRaxRsp() { b.Emit(0x48, 0x89, 0xE0) }

// MovRspRax: 48 89 C4 —— mov rsp, rax（恢复保存的 rsp）
func (b *Buffer) MovRspRax() { b.Emit(0x48, 0x89, 0xC4) }

// AndRspImm8: 48 83 E4 ib —— and rsp, imm8（符号扩展；-16 即向下 16 对齐）
func (b *Buffer) AndRspImm8(v int8) { b.Emit(0x48, 0x83, 0xE4, byte(v)) }

// MovEaxImm32: B8 id —— mov eax, imm32（写退出状态码）
func (b *Buffer) MovEaxImm32(v uint32) {
	b.Emit(0xB8)
	b.disp32(int32(v))
}

// TestRaxRax: 48 85 C0 —— test rax, rax
func (b *Buffer) TestRaxRax() { b.Emit(0x48, 0x85, 0xC0) }

// CmpRaxImm8: 48 83 F8 ib —— cmp rax, imm8（符号扩展）
func (b *Buffer) CmpRaxImm8(v int8) { b.Emit(0x48, 0x83, 0xF8, byte(v)) }

// CmpRaxImm32: 48 3D id —— cmp rax, imm32（符号扩展；resume 号可超 127）
func (b *Buffer) CmpRaxImm32(v int32) {
	b.Emit(0x48, 0x3D)
	b.disp32(v)
}

// MovRaxMemRbx: 48 8B 83 d32 —— mov rax, [rbx+disp32]
func (b *Buffer) MovRaxMemRbx(d int32) {
	b.Emit(0x48, 0x8B, 0x83)
	b.disp32(d)
}

// MovMemRbxRax: 48 89 83 d32 —— mov [rbx+disp32], rax
func (b *Buffer) MovMemRbxRax(d int32) {
	b.Emit(0x48, 0x89, 0x83)
	b.disp32(d)
}

// MovMemRbxImm32: 48 C7 83 d32 id —— mov qword [rbx+disp32], imm32（符号扩展）
func (b *Buffer) MovMemRbxImm32(d int32, v int32) {
	b.Emit(0x48, 0xC7, 0x83)
	b.disp32(d)
	b.disp32(v)
}

// CmpMemRbxImm8: 48 83 BB d32 ib —— cmp qword [rbx+disp32], imm8（符号扩展）
func (b *Buffer) CmpMemRbxImm8(d int32, v int8) {
	b.Emit(0x48, 0x83, 0xBB)
	b.disp32(d)
	b.Emit(byte(v))
}

// CmpRaxMemRbx: 48 3B 83 d32 —— cmp rax, [rbx+disp32]
func (b *Buffer) CmpRaxMemRbx(d int32) {
	b.Emit(0x48, 0x3B, 0x83)
	b.disp32(d)
}

// DecMemRbx: 48 FF 8B d32 —— dec qword [rbx+disp32]（步数预算扣减）
func (b *Buffer) DecMemRbx(d int32) {
	b.Emit(0x48, 0xFF, 0x8B)
	b.disp32(d)
}

// MovsdXmm0MemRbx: F2 0F 10 83 d32 —— movsd xmm0, [rbx+disp32]
func (b *Buffer) MovsdXmm0MemRbx(d int32) {
	b.Emit(0xF2, 0x0F, 0x10, 0x83)
	b.disp32(d)
}

// MovsdMemRbxXmm0: F2 0F 11 83 d32 —— movsd [rbx+disp32], xmm0
func (b *Buffer) MovsdMemRbxXmm0(d int32) {
	b.Emit(0xF2, 0x0F, 0x11, 0x83)
	b.disp32(d)
}

// AddsdXmm0MemRbx: F2 0F 58 83 d32 —— addsd xmm0, [rbx+disp32]
func (b *Buffer) AddsdXmm0MemRbx(d int32) {
	b.Emit(0xF2, 0x0F, 0x58, 0x83)
	b.disp32(d)
}

// SubsdXmm0MemRbx: F2 0F 5C 83 d32 —— subsd xmm0, [rbx+disp32]
func (b *Buffer) SubsdXmm0MemRbx(d int32) {
	b.Emit(0xF2, 0x0F, 0x5C, 0x83)
	b.disp32(d)
}

// MulsdXmm0MemRbx: F2 0F 59 83 d32 —— mulsd xmm0, [rbx+disp32]
func (b *Buffer) MulsdXmm0MemRbx(d int32) {
	b.Emit(0xF2, 0x0F, 0x59, 0x83)
	b.disp32(d)
}

// DivsdXmm0MemRbx: F2 0F 5E 83 d32 —— divsd xmm0, [rbx+disp32]
// IEEE 语义与 Go 的 float64 除法一致：除零得 ±Inf、0/0 得 NaN，不触发异常。
func (b *Buffer) DivsdXmm0MemRbx(d int32) {
	b.Emit(0xF2, 0x0F, 0x5E, 0x83)
	b.disp32(d)
}

// UcomisdXmm0MemRbx: 66 0F 2E 83 d32 —— ucomisd xmm0, [rbx+disp32]
// NaN 参与时置 ZF=PF=CF=1（无序），setcc 组合必须把 PF 算进去，
// 否则 NaN == NaN 会误判为真（见 translate.go 的比较翻译）。
func (b *Buffer) UcomisdXmm0MemRbx(d int32) {
	b.Emit(0x66, 0x0F, 0x2E, 0x83)
	b.disp32(d)
}

// MovqXmm1Rax: 66 48 0F 6E C8 —— movq xmm1, rax
func (b *Buffer) MovqXmm1Rax() { b.Emit(0x66, 0x48, 0x0F, 0x6E, 0xC8) }

// XorpsXmm0Xmm1: 0F 57 C1 —— xorps xmm0, xmm1（配合符号掩码做取负）
func (b *Buffer) XorpsXmm0Xmm1() { b.Emit(0x0F, 0x57, 0xC1) }

// SeteAl: 0F 94 C0 —— sete al
func (b *Buffer) SeteAl() { b.Emit(0x0F, 0x94, 0xC0) }

// SetbAl: 0F 92 C0 —— setb al
func (b *Buffer) SetbAl() { b.Emit(0x0F, 0x92, 0xC0) }

// SetbeAl: 0F 96 C0 —— setbe al
func (b *Buffer) SetbeAl() { b.Emit(0x0F, 0x96, 0xC0) }

// SetaAl: 0F 97 C0 —— seta al
func (b *Buffer) SetaAl() { b.Emit(0x0F, 0x97, 0xC0) }

// SetaeAl: 0F 93 C0 —— setae al
func (b *Buffer) SetaeAl() { b.Emit(0x0F, 0x93, 0xC0) }

// SetnpAh: 0F 9B E4 —— setnp ah（PF=0 时置 1：排除 NaN 的无序情形）
func (b *Buffer) SetnpAh() { b.Emit(0x0F, 0x9B, 0xE4) }

// AndAlAh: 20 E0 —— and al, ah
func (b *Buffer) AndAlAh() { b.Emit(0x20, 0xE0) }

// MovzxRaxAl: 48 0F B6 C0 —— movzx rax, al
func (b *Buffer) MovzxRaxAl() { b.Emit(0x48, 0x0F, 0xB6, 0xC0) }

// Je: 0F 84 rel32
func (b *Buffer) Je(label int) {
	b.Emit(0x0F, 0x84)
	b.rel32(label)
}

// Jne: 0F 85 rel32
func (b *Buffer) Jne(label int) {
	b.Emit(0x0F, 0x85)
	b.rel32(label)
}

// Js: 0F 88 rel32 —— 符号位为 1 时跳转（预算扣成负数）
func (b *Buffer) Js(label int) {
	b.Emit(0x0F, 0x88)
	b.rel32(label)
}

// Jns: 0F 89 rel32
func (b *Buffer) Jns(label int) {
	b.Emit(0x0F, 0x89)
	b.rel32(label)
}

// Ja: 0F 87 rel32
func (b *Buffer) Ja(label int) {
	b.Emit(0x0F, 0x87)
	b.rel32(label)
}

// Jae: 0F 83 rel32
func (b *Buffer) Jae(label int) {
	b.Emit(0x0F, 0x83)
	b.rel32(label)
}

// Jb: 0F 82 rel32
func (b *Buffer) Jb(label int) {
	b.Emit(0x0F, 0x82)
	b.rel32(label)
}

// Jbe: 0F 86 rel32
func (b *Buffer) Jbe(label int) {
	b.Emit(0x0F, 0x86)
	b.rel32(label)
}

// ---- M2 扩充（2026-12-04）：全局变量内联 + 预算寄存器化 ----
//
// M2 把全局变量从 helper 退出改成索引化数组直读直写：ctx 里放
// 全局值数组与 defined 数组的指针，生成代码先把基址装进 rax，
// 再用 [rax+disp32] 按下标访问（下标在翻译期定死）。步数预算
// 从内存 dec 改成 r12 寄存器 dec（r12 是 callee-saved，序幕已
// 保存），每条指令少一次内存读改写，语义与逐指令计数不变。

// MovR12MemRbx: 4C 8B A3 d32 —— mov r12, [rbx+disp32]（入口装预算）
func (b *Buffer) MovR12MemRbx(d int32) {
	b.Emit(0x4C, 0x8B, 0xA3)
	b.disp32(d)
}

// MovMemRbxR12: 4C 89 A3 d32 —— mov [rbx+disp32], r12（退出前存预算）
func (b *Buffer) MovMemRbxR12(d int32) {
	b.Emit(0x4C, 0x89, 0xA3)
	b.disp32(d)
}

// DecR12: 49 FF CC —— dec r12（步数预算扣减，寄存器版）
func (b *Buffer) DecR12() { b.Emit(0x49, 0xFF, 0xCC) }

// MovRcxMemRbx: 48 8B 8B d32 —— mov rcx, [rbx+disp32]
func (b *Buffer) MovRcxMemRbx(d int32) {
	b.Emit(0x48, 0x8B, 0x8B)
	b.disp32(d)
}

// MovMemRbxRcx: 48 89 8B d32 —— mov [rbx+disp32], rcx
func (b *Buffer) MovMemRbxRcx(d int32) {
	b.Emit(0x48, 0x89, 0x8B)
	b.disp32(d)
}

// MovRcxMemRaxDisp: 48 8B 88 d32 —— mov rcx, [rax+disp32]（读全局槽）
func (b *Buffer) MovRcxMemRaxDisp(d int32) {
	b.Emit(0x48, 0x8B, 0x88)
	b.disp32(d)
}

// MovMemRaxDispRcx: 48 89 88 d32 —— mov [rax+disp32], rcx（写全局槽）
func (b *Buffer) MovMemRaxDispRcx(d int32) {
	b.Emit(0x48, 0x89, 0x88)
	b.disp32(d)
}

// MovMemRaxDispImm32: 48 C7 80 d32 id —— mov qword [rax+disp32], imm32（置 defined）
func (b *Buffer) MovMemRaxDispImm32(d int32, v int32) {
	b.Emit(0x48, 0xC7, 0x80)
	b.disp32(d)
	b.disp32(v)
}

// CmpMemRaxDispImm8: 48 83 B8 d32 ib —— cmp qword [rax+disp32], imm8（查 defined）
func (b *Buffer) CmpMemRaxDispImm8(d int32, v int8) {
	b.Emit(0x48, 0x83, 0xB8)
	b.disp32(d)
	b.Emit(byte(v))
}

// ---- --dump-asm 注释通道 ----
//
// 翻译层每发一条机器指令前先 Mark 一行汇编文本；DumpAsm 把
// 「偏移 + 字节 + 文本」拼成可读的反汇编。字节从最终 code 里
// 按相邻 Mark 的偏移切分，所以 Mark 必须紧贴它描述的指令。

type asmLine struct {
	off  int
	text string
}

// Mark 在当前位置登记一行汇编注释（--dump-asm 用）。
func (b *Buffer) Mark(text string) {
	b.lines = append(b.lines, asmLine{off: len(b.code), text: text})
}

// DumpAsm 渲染带注释的汇编文本。须在 Bytes() 之后调用，
// 这样跳转字节已回填、与实际执行的机器码一致。
func (b *Buffer) DumpAsm(name string) (string, error) {
	code, err := b.Bytes()
	if err != nil {
		return "", err
	}
	if name == "" {
		name = "<script>"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "== %s (native, %d bytes) ==\n", name, len(code))
	for i, ln := range b.lines {
		end := len(code)
		if i+1 < len(b.lines) {
			end = b.lines[i+1].off
		}
		if ln.off > end || ln.off > len(code) {
			end = ln.off
		}
		var hex strings.Builder
		for _, c := range code[ln.off:end] {
			fmt.Fprintf(&hex, "%02x ", c)
		}
		fmt.Fprintf(&sb, "%04x  %-30s %s\n", ln.off, strings.TrimSpace(hex.String()), ln.text)
	}
	return sb.String(), nil
}
