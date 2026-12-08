package codegen_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/OL486/minilang/internal/codegen"
	"github.com/OL486/minilang/internal/compiler"
	"github.com/OL486/minilang/internal/lexer"
	"github.com/OL486/minilang/internal/parser"
	"github.com/OL486/minilang/internal/vm"
)

func internStub() func(string) int {
	m := make(map[string]int)
	return func(s string) int {
		if i, ok := m[s]; ok {
			return i
		}
		i := len(m)
		m[s] = i
		return i
	}
}

func chunkOf(t *testing.T, src string) *vm.Chunk {
	t.Helper()
	tokens, lexErrs := lexer.New(src).Scan()
	if len(lexErrs) > 0 {
		t.Fatalf("词法错误：%v", lexErrs[0])
	}
	stmts, parseErrs := parser.New(tokens).Parse()
	if len(parseErrs) > 0 {
		t.Fatalf("语法错误：%v", parseErrs[0])
	}
	fn, compErrs := compiler.CompileProgram(vm.NewVM(&bytes.Buffer{}), stmts)
	if len(compErrs) > 0 {
		t.Fatalf("编译错误：%v", compErrs[0])
	}
	return fn.Chunk
}

// M3：含 OP_CLOSURE / OP_CALL 的 Chunk 应翻译成功，调用类
// 指令走 helper 出口，push 类指令带栈上限检查。
func TestTranslateFunctionChunk(t *testing.T) {
	chunk := chunkOf(t, "fn f(x) { return x + 1; } print f(1);")
	prog, err := codegen.Translate(chunk, internStub(), internStub())
	if err != nil {
		t.Fatalf("Translate 失败：%v", err)
	}
	dump := prog.DumpAsm()
	for _, want := range []string{"OP_CLOSURE", "OP_CALL", "栈上限检查", "stack_overflow"} {
		if !strings.Contains(dump, want) {
			t.Errorf("dump 应包含 %q\n%s", want, dump)
		}
	}
	// 槽位：槽 0 + 闭包 + 参数 + print 的操作数，最深 3。
	if prog.MaxSlots() != 3 {
		t.Errorf("MaxSlots = %d，期望 3", prog.MaxSlots())
	}
}

func TestTranslateSlotsAndDump(t *testing.T) {
	prog, err := codegen.Translate(chunkOf(t, "print 1;"), internStub(), internStub())
	if err != nil {
		t.Fatalf("Translate 失败：%v", err)
	}
	// 槽 0（脚本闭包位）+ 1 个常量操作数槽。
	if prog.MaxSlots() != 2 {
		t.Errorf("MaxSlots = %d，期望 2", prog.MaxSlots())
	}
	dump := prog.DumpAsm()
	for _, want := range []string{"== <script> (native,", "OP_CONSTANT", "OP_PRINT", "OP_RETURN", "ret"} {
		if !strings.Contains(dump, want) {
			t.Errorf("dump 应包含 %q\n%s", want, dump)
		}
	}
}

func TestTranslateControlFlowDepth(t *testing.T) {
	src := `let s = 0;
let i = 0;
while (i < 10) {
  if (i % 2 == 0) { s = s + i; } else { s = s + 1; }
  i = i + 1;
}
print s;
`
	prog, err := codegen.Translate(chunkOf(t, src), internStub(), internStub())
	if err != nil {
		t.Fatalf("Translate 失败：%v", err)
	}
	// 全局变量不占槽；最深处是 i % 2 == 0 的两个操作数：槽 0 + 2 = 3。
	if prog.MaxSlots() != 3 {
		t.Errorf("MaxSlots = %d，期望 3", prog.MaxSlots())
	}
	dump := prog.DumpAsm()
	for _, want := range []string{"OP_LOOP", "OP_JUMP_IF_FALSE", "循环回边"} {
		if !strings.Contains(dump, want) {
			t.Errorf("dump 应包含 %q", want)
		}
	}
}

func TestTranslateUnreachableCode(t *testing.T) {
	// 顶层 return 之后的指令不可达：翻译应生成陷阱而非报错。
	// （Gap-3 修复合入后顶层 return 变成编译错误，本测试自动跳过。）
	tokens, _ := lexer.New("return 5; print 1;").Scan()
	stmts, parseErrs := parser.New(tokens).Parse()
	if len(parseErrs) > 0 {
		t.Skipf("解析失败（环境差异）：%v", parseErrs[0])
	}
	fn, compErrs := compiler.CompileProgram(vm.NewVM(&bytes.Buffer{}), stmts)
	if len(compErrs) > 0 {
		t.Skipf("顶层 return 已是编译错误：%v", compErrs[0])
	}
	prog, err := codegen.Translate(fn.Chunk, internStub(), internStub())
	if err != nil {
		t.Fatalf("Translate 失败：%v", err)
	}
	if !strings.Contains(prog.DumpAsm(), "不可达") {
		t.Errorf("dump 应标注不可达指令\n%s", prog.DumpAsm())
	}
}

// M2：全局访问应内联成 [ctx.globals] 直读直写，不再有 helper 出口。
func TestTranslateGlobalsInline(t *testing.T) {
	prog, err := codegen.Translate(chunkOf(t, "let x = 1; x = 2; print x;"), internStub(), internStub())
	if err != nil {
		t.Fatalf("Translate 失败：%v", err)
	}
	dump := prog.DumpAsm()
	for _, want := range []string{"OP_DEFINE_GLOBAL", "OP_GET_GLOBAL", "OP_SET_GLOBAL",
		"mov rax, [ctx.globals]", "defined[0] = 1", "dec r12"} {
		if !strings.Contains(dump, want) {
			t.Errorf("dump 应包含 %q\n%s", want, dump)
		}
	}
	// 三条全局指令都不应产生 helper 退出：dump 里 STATUS_HELPER
	// 只应出现于 print 的那一次。
	if n := strings.Count(dump, "STATUS_HELPER"); n != 1 {
		t.Errorf("STATUS_HELPER 出现 %d 次，期望 1（只有 print）\n%s", n, dump)
	}
}

// M2 新编码指令的字节抽查：与 Intel 手册对照，防止 ModRM 写错。
func TestEncodeM2Instructions(t *testing.T) {
	b := codegen.NewBuffer()
	b.MovR12MemRbx(8)
	b.DecR12()
	b.MovMemRbxR12(8)
	b.MovRcxMemRbx(136)
	b.MovMemRaxDispRcx(16)
	b.MovRcxMemRaxDisp(24)
	b.MovMemRbxRcx(144)
	b.MovMemRaxDispImm32(0, 1)
	b.CmpMemRaxDispImm8(8, 0)
	got, err := b.Bytes()
	if err != nil {
		t.Fatalf("Bytes 失败：%v", err)
	}
	want := []byte{
		0x4C, 0x8B, 0xA3, 0x08, 0x00, 0x00, 0x00, // mov r12, [rbx+8]
		0x49, 0xFF, 0xCC, // dec r12
		0x4C, 0x89, 0xA3, 0x08, 0x00, 0x00, 0x00, // mov [rbx+8], r12
		0x48, 0x8B, 0x8B, 0x88, 0x00, 0x00, 0x00, // mov rcx, [rbx+136]
		0x48, 0x89, 0x88, 0x10, 0x00, 0x00, 0x00, // mov [rax+16], rcx
		0x48, 0x8B, 0x88, 0x18, 0x00, 0x00, 0x00, // mov rcx, [rax+24]
		0x48, 0x89, 0x8B, 0x90, 0x00, 0x00, 0x00, // mov [rbx+144], rcx
		0x48, 0xC7, 0x80, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, // mov qword [rax+0], 1
		0x48, 0x83, 0xB8, 0x08, 0x00, 0x00, 0x00, 0x00, // cmp qword [rax+8], 0
	}
	if !bytes.Equal(got, want) {
		t.Errorf("编码不一致\ngot:  % x\nwant: % x", got, want)
	}
}

// 新编码指令的字节抽查：与 Intel 手册对照，防止 ModRM 写错。
func TestEncodeM1Instructions(t *testing.T) {
	b := codegen.NewBuffer()
	b.MovRaxMemRbx(112)
	b.MovMemRbxImm32(16, 2)
	b.DecMemRbx(8)
	b.CmpMemRbxImm8(112, 2)
	b.UcomisdXmm0MemRbx(120)
	b.SetnpAh()
	b.AndRspImm8(-16)
	got, err := b.Bytes()
	if err != nil {
		t.Fatalf("Bytes 失败：%v", err)
	}
	want := []byte{
		0x48, 0x8B, 0x83, 0x70, 0x00, 0x00, 0x00, // mov rax, [rbx+112]
		0x48, 0xC7, 0x83, 0x10, 0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00, // mov qword [rbx+16], 2
		0x48, 0xFF, 0x8B, 0x08, 0x00, 0x00, 0x00, // dec qword [rbx+8]
		0x48, 0x83, 0xBB, 0x70, 0x00, 0x00, 0x00, 0x02, // cmp qword [rbx+112], 2
		0x66, 0x0F, 0x2E, 0x83, 0x78, 0x00, 0x00, 0x00, // ucomisd xmm0, [rbx+120]
		0x0F, 0x9B, 0xE4, // setnp ah
		0x48, 0x83, 0xE4, 0xF0, // and rsp, -16
	}
	if !bytes.Equal(got, want) {
		t.Errorf("编码不一致\ngot:  % x\nwant: % x", got, want)
	}
}
