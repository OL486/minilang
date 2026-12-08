// Package native 是 minilang 原生代码生成（--engine=native）的运行时层：
// 把机器码装进可执行内存，并通过 Plan 9 汇编跳板跳进去执行。
//
// 本文件是 spike 阶段的成果（2026-12-02）：只验证「mmap 可执行内存 +
// Plan 9 汇编 trampoline + 手写机器码」这条路线走不走得通，不做
// Chunk → 机器码的翻译（那是 internal/codegen 在 M1 的事）。
// spike 结论见 docs/06-native-codegen.md。
//
// 平台：只支持 linux/amd64。其他平台 Load 返回 ErrUnsupported，
// 调用方据此跳过 native 引擎（与规划一致：先 Linux x86-64 only）。
package native

import (
	"errors"
	"unsafe"
)

// ErrUnsupported 表示当前平台不支持原生代码执行。
var ErrUnsupported = errors.New("native: 当前平台不支持原生代码执行（仅 linux/amd64）")

// ErrClosed 表示 Func 已释放后仍被调用。
var ErrClosed = errors.New("native: Func 已关闭")

// Func 是一段已装入可执行内存的机器码。
// 零值不可用，必须由 Load 创建；用完调用 Close 释放内存。
type Func struct {
	mem    []byte // mmap 出来的可执行内存（unsupported 平台为 nil）
	closed bool
}

// CallInt 以 int64 参数调用机器码并返回 int64 结果。
// 约定：参数进 RDI，结果从 RAX 取（System V AMD64 的前两个位置，
// 与 Go 汇编跳板的衔接方式见 trampoline_amd64.s）。
func (f *Func) CallInt(arg int64) (int64, error) {
	if f.closed || f.mem == nil {
		return 0, ErrClosed
	}
	return callInt(unsafe.Pointer(&f.mem[0]), arg), nil
}

// CallPtr 以指针参数调用机器码并返回 int64 结果。
// 约定：指针进 RDI，结果从 RAX 取。M1 的 codegen 用它把运行
// 上下文（ctx）交给生成代码，返回值是退出状态码。
func (f *Func) CallPtr(ptr unsafe.Pointer) (int64, error) {
	if f.closed || f.mem == nil {
		return 0, ErrClosed
	}
	return callInt(unsafe.Pointer(&f.mem[0]), int64(uintptr(ptr))), nil
}

// CallFloat 以 float64 参数调用机器码并返回 float64 结果。
// 约定：参数进 XMM0，结果从 XMM0 取（minilang 的 number 就是 float64，
// M1 的算术翻译直接走这条路）。
func (f *Func) CallFloat(arg float64) (float64, error) {
	if f.closed || f.mem == nil {
		return 0, ErrClosed
	}
	return callFloat(unsafe.Pointer(&f.mem[0]), arg), nil
}

// Close 释放可执行内存。可重复调用。
func (f *Func) Close() error {
	if f.closed {
		return nil
	}
	f.closed = true
	if f.mem == nil {
		return nil
	}
	mem := f.mem
	f.mem = nil
	return munmap(mem)
}
