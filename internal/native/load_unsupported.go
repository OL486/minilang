//go:build !(linux && amd64)

package native

import "unsafe"

// 非 linux/amd64 平台：包能编译，Load 明确报错。
// --engine=native 在这些平台上由调用方提示不支持，而不是崩溃。

func callInt(ptr unsafe.Pointer, arg int64) int64       { return 0 }
func callFloat(ptr unsafe.Pointer, arg float64) float64 { return 0 }

func Load(code []byte) (*Func, error) {
	return nil, ErrUnsupported
}

func munmap(mem []byte) error { return nil }
