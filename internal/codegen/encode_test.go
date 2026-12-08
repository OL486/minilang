package codegen

import (
	"bytes"
	"testing"
)

// 编码器自身的验收：字节序列与回填偏移逐字节核对，
// 不依赖 native 执行（任何平台都能跑）。

func TestEncodeAdd42Bytes(t *testing.T) {
	b := NewBuffer()
	b.MovRaxRdi()
	b.AddRaxImm8(42)
	b.Ret()
	got, err := b.Bytes()
	if err != nil {
		t.Fatalf("Bytes 出错：%v", err)
	}
	want := []byte{0x48, 0x89, 0xF8, 0x48, 0x83, 0xC0, 0x2A, 0xC3}
	if !bytes.Equal(got, want) {
		t.Errorf("编码 = % X, 期望 % X", got, want)
	}
}

func TestEncodeForwardJumpPatch(t *testing.T) {
	b := NewBuffer()
	target := b.Label()
	b.Jmp(target) // E9 + rel32，占 5 字节
	b.Ret()       // 偏移 5
	b.Bind(target)
	b.Ret() // 目标在偏移 6
	got, err := b.Bytes()
	if err != nil {
		t.Fatalf("Bytes 出错：%v", err)
	}
	// rel32 = 目标(6) − 下一条指令(5) = 1
	want := []byte{0xE9, 0x01, 0x00, 0x00, 0x00, 0xC3, 0xC3}
	if !bytes.Equal(got, want) {
		t.Errorf("编码 = % X, 期望 % X", got, want)
	}
}

func TestEncodeBackwardJumpPatch(t *testing.T) {
	b := NewBuffer()
	top := b.Label()
	b.Bind(top)
	b.Ret()    // 偏移 0
	b.Jmp(top) // E9 在偏移 1，rel32 在偏移 2..5
	got, err := b.Bytes()
	if err != nil {
		t.Fatalf("Bytes 出错：%v", err)
	}
	// rel32 = 目标(0) − 下一条指令(6) = −6 = 0xFFFFFFFA
	want := []byte{0xC3, 0xE9, 0xFA, 0xFF, 0xFF, 0xFF}
	if !bytes.Equal(got, want) {
		t.Errorf("编码 = % X, 期望 % X", got, want)
	}
}

func TestEncodeUnboundLabel(t *testing.T) {
	b := NewBuffer()
	b.Jmp(b.Label())
	if _, err := b.Bytes(); err == nil {
		t.Error("未绑定标签应报错，而不是静默填零偏移")
	}
}
