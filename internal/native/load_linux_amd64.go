//go:build linux && amd64

package native

import (
	"fmt"
	"syscall"
	"unsafe"
)

// callInt / callFloat 是 Plan 9 汇编跳板（见 trampoline_amd64.s）：
// 把代码指针挪进寄存器、CALL 过去、按约定接回返回值。
func callInt(ptr unsafe.Pointer, arg int64) int64
func callFloat(ptr unsafe.Pointer, arg float64) float64

// Load 把机器码装入一块 PROT_READ|PROT_WRITE|PROT_EXEC 的匿名映射内存。
//
// 为什么用 RWX 而不是先写后改 PROT_EXEC：spike 阶段图简单，且标准库
// syscall 没有现成的 mprotect 封装（要走 RawSyscall）。M1 若要收紧，
// 可以在拷入后用 SYS_MPROTECT 去掉写权限——记在 docs/06 的待办里，
// 不影响路线结论。
//
// 空代码直接报错：跳进一块全零内存等于执行 ADD [RAX],AL 之类的垃圾，
// 必须在装入时挡住，而不是崩在执行时。
func Load(code []byte) (*Func, error) {
	if len(code) == 0 {
		return nil, fmt.Errorf("native: 机器码为空")
	}
	mem, err := syscall.Mmap(-1, 0, len(code),
		syscall.PROT_READ|syscall.PROT_WRITE|syscall.PROT_EXEC,
		syscall.MAP_PRIVATE|syscall.MAP_ANONYMOUS)
	if err != nil {
		return nil, fmt.Errorf("native: mmap 可执行内存失败：%v", err)
	}
	copy(mem, code)
	return &Func{mem: mem}, nil
}

func munmap(mem []byte) error {
	if err := syscall.Munmap(mem); err != nil {
		return fmt.Errorf("native: munmap 失败：%v", err)
	}
	return nil
}
