//go:build linux && amd64

package codegen_test

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/OL486/minilang/internal/codegen"
	"github.com/OL486/minilang/internal/compiler"
	"github.com/OL486/minilang/internal/lexer"
	"github.com/OL486/minilang/internal/parser"
	"github.com/OL486/minilang/internal/vm"
)

// compileChunk 走与 CLI 相同的流水线：词法 → 语法 → 编译。
// 返回脚本 Chunk 与作为编译器 Allocator 的 VM（native 执行不需要它，
// 但编译需要它分配函数与字符串常量）。参数用 testing.TB，
// 基准测试也能复用。
func compileChunk(t testing.TB, src string) (*vm.Chunk, *vm.VM) {
	t.Helper()
	tokens, lexErrs := lexer.New(src).Scan()
	if len(lexErrs) > 0 {
		t.Fatalf("词法错误：%v", lexErrs[0])
	}
	stmts, parseErrs := parser.New(tokens).Parse()
	if len(parseErrs) > 0 {
		t.Fatalf("语法错误：%v", parseErrs[0])
	}
	machine := vm.NewVM(&bytes.Buffer{})
	fn, compErrs := compiler.CompileProgram(machine, stmts)
	if len(compErrs) > 0 {
		t.Fatalf("编译错误：%v", compErrs[0])
	}
	return fn.Chunk, machine
}

func runNative(t *testing.T, src string) (string, error) {
	t.Helper()
	chunk, _ := compileChunk(t, src)
	var out bytes.Buffer
	r := codegen.NewRunner(&out)
	_, err := r.RunChunk(chunk)
	return out.String(), err
}

func runVM(t *testing.T, src string) (string, error) {
	t.Helper()
	chunk, machine := compileChunk(t, src)
	var out bytes.Buffer
	machine = vm.NewVM(&out)
	// 用新 VM 重新编译，避免编译期 VM 与执行期 VM 混用。
	_ = chunk
	tokens, _ := lexer.New(src).Scan()
	stmts, _ := parser.New(tokens).Parse()
	fn, compErrs := compiler.CompileProgram(machine, stmts)
	if len(compErrs) > 0 {
		t.Fatalf("编译错误：%v", compErrs[0])
	}
	_, err := machine.RunScript(fn)
	return out.String(), err
}

// assertSameOutput 断言 native 与 VM 的输出逐字节一致、错误文案一致。
func assertSameOutput(t *testing.T, src string) {
	t.Helper()
	gotN, errN := runNative(t, src)
	gotV, errV := runVM(t, src)
	if gotN != gotV {
		t.Errorf("输出不一致\nnative: %q\nvm:     %q\n程序:\n%s", gotN, gotV, src)
	}
	if (errN == nil) != (errV == nil) {
		t.Errorf("报错不一致：native=%v vm=%v\n程序:\n%s", errN, errV, src)
	} else if errN != nil && errN.Error() != errV.Error() {
		t.Errorf("错误文案不一致\nnative: %v\nvm:     %v\n程序:\n%s", errN, errV, src)
	}
}

func TestNativeBasicsExample(t *testing.T) {
	data, err := os.ReadFile("../../examples/01-basics.ml")
	if err != nil {
		t.Fatalf("读示例失败：%v", err)
	}
	assertSameOutput(t, string(data))
}

func TestNativeIterativeFib(t *testing.T) {
	src := `let a = 0;
let b = 1;
let i = 0;
while (i < 20) {
  let t = a + b;
  a = b;
  b = t;
  i = i + 1;
}
print a;
`
	got, err := runNative(t, src)
	if err != nil {
		t.Fatalf("native 执行失败：%v", err)
	}
	if got != "6765\n" {
		t.Errorf("fib(20) = %q，期望 \"6765\\n\"", got)
	}
	assertSameOutput(t, src)
}

func TestNativeArithmetic(t *testing.T) {
	cases := []string{
		"print 1 + 2 * 3;",
		"print (1 + 2) * 3;",
		"print 10 / 4;",
		"print 1 / 0;",
		"print -1 / 0;",
		"print 0 / 0;",
		"print 7 % 3;",
		"print -7 % 3;",
		"print 7 % -3;",
		"print 5.5 % 2;",
		"print -0.0;",
		"print 1 / -0.0;",
		"print 9007199254740992 + 1;",
		"print 9007199254740992 == 9007199254740993;",
		"print 0.1 + 0.2;",
		"print 2 < 3;",
		"print 3 <= 3;",
		"print 3 > 4;",
		"print 4 >= 4;",
		"print 0/0 == 0/0;",
		"print 0/0 < 1;",
		"print 0/0 >= 1;",
		"print 1 == 1.0;",
		"print 1 == \"1\";",
		"print nil == nil;",
		"print nil == false;",
		"print true == false;",
		"print !0;",
		"print !\"\";",
		"print !nil;",
		"print --5;",
	}
	for _, src := range cases {
		assertSameOutput(t, src)
	}
}

func TestNativeStrings(t *testing.T) {
	cases := []string{
		`print "a" + "b" + "c";`,
		`print "abc" < "abd";`,
		`print "abc" == "abc";`,
		`print "abc" != "abd";`,
		`print "b" > "a";`,
		`print "" == "";`,
		`let s = "x"; s = s + s; print s;`,
		`print "z" <= "z";`,
		`print "z" >= "y";`,
	}
	for _, src := range cases {
		assertSameOutput(t, src)
	}
}

func TestNativeControlFlow(t *testing.T) {
	cases := []string{
		"if (true) { print 1; } else { print 2; }",
		"if (false) { print 1; } else { print 2; }",
		"if (0) { print \"zero truthy\"; }",
		"print false && undefined_thing;",
		"print true || undefined_thing;",
		"print true && 42;",
		"print false || \"fallback\";",
		"let i = 0; while (i < 3) { print i; i = i + 1; }",
		"let x = 1; { let x = 2; print x; } print x;",
		"let x = 1; { x = 2; } print x;",
		"let s = 0; let i = 1; while (i <= 100) { s = s + i; i = i + 1; } print s;",
		"let i = 0; while (i < 5) { if (i % 2 == 0) { print i; } i = i + 1; }",
		"let a = 5; a = a * 2 + 1; print a;",
		"print 1; print 2; print 3;",
		"let x = nil; print x;",
	}
	for _, src := range cases {
		assertSameOutput(t, src)
	}
}

func TestNativeErrorsMatchVM(t *testing.T) {
	cases := []string{
		"print undefined_var;",
		"undefined_var = 3;",
		"print 1 + \"a\";",
		"print \"a\" - 1;",
		"print true + 1;",
		"print nil * 2;",
		"print 1 < \"a\";",
		"print true < false;",
		"print -\"a\";",
		"print -nil;",
		"let x = 1; print x + true;",
		"print 1; print undefined_var; print 2;",
	}
	for _, src := range cases {
		assertSameOutput(t, src)
	}
}

func TestNativeBudgetExceeded(t *testing.T) {
	src := "while (true) { }"
	_, errN := runNative(t, src)
	_, errV := runVM(t, src)
	if errN == nil || errV == nil {
		t.Fatalf("无限循环应报错：native=%v vm=%v", errN, errV)
	}
	if errN.Error() != errV.Error() {
		t.Errorf("预算错误不一致\nnative: %v\nvm:     %v", errN, errV)
	}
}

// M3：函数调用与闭包。全部用 assertSameOutput 与 VM 逐字节
// 对比输出与错误文案——native 的调用语义（帧布局、预算、
// 深度/栈上限、错误位置）与 VM 逐项对齐是 M3 的验收标准。
func TestNativeFunctions(t *testing.T) {
	cases := []string{
		"fn f(x) { return x + 1; } print f(1);",
		"fn fib(n) { if (n < 2) { return n; } return fib(n - 1) + fib(n - 2); } print fib(20);",
		"fn fact(n) { fn helper(n, acc) { if (n < 2) { return acc; } return helper(n - 1, acc * n); } return helper(n, 1); } print fact(10); print fact(20);",
		"fn isEven(n) { if (n == 0) { return true; } return isOdd(n - 1); } fn isOdd(n) { if (n == 0) { return false; } return isEven(n - 1); } print isEven(10); print isOdd(7);",
		"fn makeCounter() { let count = 0; fn inc() { count = count + 1; return count; } return inc; } let c1 = makeCounter(); let c2 = makeCounter(); print c1(); print c1(); print c2(); print c1();",
		"fn outer(a) { fn middle(b) { fn inner(c) { return a + b + c; } return inner; } return middle; } print outer(1)(2)(3);",
		"fn apply(g, x) { return g(x); } fn twice(n) { return n * 2; } print apply(twice, 21);",
		"fn add(a, b) { return a + b; } let f = add; print f(2, 3); print f;",
		"fn f() { return; } print f();",
		"fn f() { } print f();",
		"fn f(x) { if (x > 0) { return \"pos\"; } return \"neg\"; } print f(1); print f(-1);",
		"fn makePair() { let v = 0; fn bump() { v = v + 10; return v; } fn read() { return v; } bump(); bump(); return read(); } print makePair();",
		"fn f() { return 1; } print f == f; print f != f;",
		"fn mk() { fn g() { return 1; } return g; } print mk() == mk(); let a = mk(); print a == a;",
		"fn f() { return 1; } print !f; if (f) { print \"truthy\"; }",
		"print clock; print clock() >= 0; let t1 = clock(); let t2 = clock(); print t2 >= t1;",
		"fn side() { print \"SIDE\"; return true; } print false && side(); print true || side(); print true && side();",
		"fn buildChain(n) { if (n == 0) { return nil; } let me = n; fn get() { return me; } print get(); return buildChain(n - 1); } buildChain(3);",
		"fn sumTo(n) { fn loop(i, acc) { if (i > n) { return acc; } return loop(i + 1, acc + i); } return loop(1, 0); } print sumTo(100);",
		"let fs0 = nil; let fs1 = nil; let i = 0; while (i < 2) { let v = i * 10; fn g() { return v; } if (i == 0) { fs0 = g; } else { fs1 = g; } i = i + 1; } print fs0(); print fs1();",
		"fn m() { let g0 = nil; let g1 = nil; let i = 0; while (i < 2) { fn g() { return i; } if (i == 0) { g0 = g; } else { g1 = g; } i = i + 1; } print g0(); print g1(); } m();",
		"fn f() { return \"x\"; } print f() + f();",
		"fn f() { let x = 1; { let x = 2; print x; } print x; } f();",
		"fn counter() { let n = 100; fn dec() { n = n - 1; if (n == 0) { return \"done\"; } return dec(); } return dec; } let d = counter(); print d();",
	}
	for _, src := range cases {
		assertSameOutput(t, src)
	}
}

func TestNativeCallErrors(t *testing.T) {
	cases := []string{
		"fn f(x) { return x; } print f();",
		"fn f(x) { return x; } print f(1, 2);",
		"fn f() { return 1; } print f(1);",
		"print clock(1);",
		"let x = 42; print x();",
		"let s = \"hi\"; print s();",
		"let b = true; print b();",
		"let n = nil; print n();",
		"fn f() { return 1; } print f + 1;",
		"fn f() { return 1; } print -f;",
		"fn f() { return 1; } print f < f;",
		"fn f() { return undefined_var; } print f();",
		"fn f() { print 1; print undefined_var; } f(); print 2;",
		"fn f() { return f; } print f()();",
	}
	for _, src := range cases {
		assertSameOutput(t, src)
	}
}

// M3：深度与栈上限的报错须与 VM 同文案同位置。窄帧无限递归
// 先撞 FramesMax；宽帧（40 个局部）先撞 StackMax；预算在
// 被调帧内耗尽时位置落在被调函数里。
func TestNativeRecursionLimits(t *testing.T) {
	assertSameOutput(t, "fn f() { return f(); } print f();")
	assertSameOutput(t, "fn f(n) { return f(n + 1); } print f(0);")
	assertSameOutput(t, "fn f() { while (true) { } } f();")
	assertSameOutput(t, "fn f(n) { if (n == 0) { return 0; } return f(n - 1) + 1; } print f(500);")

	var sb strings.Builder
	sb.WriteString("fn f(n) {\n")
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&sb, "  let a%d = n;\n", i)
	}
	sb.WriteString("  if (n <= 0) { return a0; }\n  return f(n - 1) + a39;\n}\nprint f(100000);\n")
	assertSameOutput(t, sb.String())
}

func TestNativeFunctionExamples(t *testing.T) {
	for _, name := range []string{"03-closures.ml", "04-recursion.ml", "06-clock-timing.ml"} {
		data, err := os.ReadFile("../../examples/" + name)
		if err != nil {
			t.Fatalf("读示例失败：%v", err)
		}
		assertSameOutput(t, string(data))
	}
}

// M3：REPL 场景——函数与闭包跨 Chunk 存活（闭包表在 Runner 上，
// 被闭包引用的子 Program 不随 RunChunk 的 Close 释放）。
func TestNativeRunnerPersistsFunctions(t *testing.T) {
	var out bytes.Buffer
	r := codegen.NewRunner(&out)
	chunk1, _ := compileChunk(t, "fn makeCounter() { let c = 0; fn inc() { c = c + 1; return c; } return inc; } let counter = makeCounter();")
	if _, err := r.RunChunk(chunk1); err != nil {
		t.Fatalf("第一段失败：%v", err)
	}
	chunk2, _ := compileChunk(t, "print counter(); print counter();")
	if _, err := r.RunChunk(chunk2); err != nil {
		t.Fatalf("第二段失败：%v", err)
	}
	chunk3, _ := compileChunk(t, "fn fib(n) { if (n < 2) { return n; } return fib(n - 1) + fib(n - 2); } print fib(15);")
	if _, err := r.RunChunk(chunk3); err != nil {
		t.Fatalf("第三段失败：%v", err)
	}
	chunk4, _ := compileChunk(t, "print fib(10); print counter();")
	if _, err := r.RunChunk(chunk4); err != nil {
		t.Fatalf("第四段失败：%v", err)
	}
	if out.String() != "1\n2\n610\n55\n3\n" {
		t.Errorf("跨 Chunk 函数/闭包：输出 %q", out.String())
	}
	if res, ok := r.LookupGlobal("counter"); !ok || res.Fn != "<fn inc>" {
		t.Errorf("LookupGlobal(counter) = %+v, %v", res, ok)
	}
}

func TestNativeRunnerPersistsGlobals(t *testing.T) {
	var out bytes.Buffer
	r := codegen.NewRunner(&out)
	chunk1, _ := compileChunk(t, "let x = 41;")
	if _, err := r.RunChunk(chunk1); err != nil {
		t.Fatalf("第一段失败：%v", err)
	}
	chunk2, _ := compileChunk(t, "print x + 1;")
	if _, err := r.RunChunk(chunk2); err != nil {
		t.Fatalf("第二段失败：%v", err)
	}
	if out.String() != "42\n" {
		t.Errorf("跨 Chunk 全局变量：输出 %q，期望 \"42\\n\"", out.String())
	}
	if res, ok := r.LookupGlobal("x"); !ok || res.Pay == 0 {
		t.Errorf("LookupGlobal(x) = %+v, %v", res, ok)
	}
}

// 回归：helper 站点超过 127 时 resume 分派曾用 int8 比较而溢出，
// 大程序会误报内部错误（差分 fuzz 抓到）。这里造 200 个 print
// 站点（每块一个常量，避开 256 常量池上限）。
func TestNativeManyHelperSites(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 200; i++ {
		sb.WriteString("{ let x = 1; print x; }\n")
	}
	assertSameOutput(t, sb.String())
}

func TestNativeDumpAsm(t *testing.T) {
	chunk, _ := compileChunk(t, "print 1 + 2;")
	r := codegen.NewRunner(&bytes.Buffer{})
	prog, err := r.Compile(chunk)
	if err != nil {
		t.Fatalf("Compile 失败：%v", err)
	}
	defer prog.Close()
	dump := prog.DumpAsm()
	for _, want := range []string{"OP_ADD", "addsd", "dec r12", "STATUS_HELPER"} {
		if !strings.Contains(dump, want) {
			t.Errorf("dump-asm 应包含 %q\n%s", want, dump)
		}
	}
}

// M2：全局变量内联后的行为验收。顶层 let 即全局，下面的循环
// 每轮多次读写全局——M1 时每次读写都 helper 退出，M2 应直读直写
// 且结果与 VM 逐字节一致。
func TestNativeGlobalsInline(t *testing.T) {
	cases := []string{
		"let s = 0; let i = 0; while (i < 100000) { s = s + i; i = i + 1; } print s;",
		"let x = 1; x = \"s\"; print x; x = true; print x; x = nil; print x;",
		"let a = 1; let b = 2; let c = 3; print a + b + c; b = a * c; print b;",
		"let x = 5; { x = 6; } print x;",
		"let s = \"\"; let i = 0; while (i < 5) { s = s + \"ab\"; i = i + 1; } print s;",
	}
	for _, src := range cases {
		assertSameOutput(t, src)
	}
}

// M2：运行时错误之前定义的全局应保留（与 VM 一致：VM 的 globals
// map 边执行边写，报错不回滚）。内联实现直接写 Runner 数组，
// 天然满足；这条测试钉住它，防止将来改成拷贝进出时回滚。
func TestNativeGlobalSurvivesError(t *testing.T) {
	var out bytes.Buffer
	r := codegen.NewRunner(&out)
	chunk1, _ := compileChunk(t, "let a = 7; print undefined_var;")
	if _, err := r.RunChunk(chunk1); err == nil {
		t.Fatal("第一段应报未定义变量")
	}
	if res, ok := r.LookupGlobal("a"); !ok || res.Pay == 0 {
		t.Fatalf("报错前定义的全局应保留：LookupGlobal(a) = %+v, %v", res, ok)
	}
	chunk2, _ := compileChunk(t, "print a;")
	if _, err := r.RunChunk(chunk2); err != nil {
		t.Fatalf("第二段失败：%v", err)
	}
	if out.String() != "7\n" {
		t.Errorf("输出 %q，期望 \"7\\n\"", out.String())
	}
	// 从未定义过的名字：下标在编译期已分配，但 LookupGlobal 仍应报未定义。
	if _, ok := r.LookupGlobal("undefined_var"); ok {
		t.Error("undefined_var 不应被视为已定义")
	}
}

// M2 性能回归基准：全局变量循环（M1 的短板）与局部变量循环对照。
// 数字只作回归参照，不设硬性阈值（共享 VM 噪声大）。
func BenchmarkNativeGlobalLoop(b *testing.B) {
	chunk, _ := compileChunk(b, "let s = 0; let i = 0; while (i < 1000000) { s = s + i; i = i + 1; }")
	r := codegen.NewRunner(&bytes.Buffer{})
	prog, err := r.Compile(chunk)
	if err != nil {
		b.Fatalf("Compile 失败：%v", err)
	}
	defer prog.Close()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := prog.Run(); err != nil {
			b.Fatalf("Run 失败：%v", err)
		}
	}
}

func BenchmarkNativeLocalLoop(b *testing.B) {
	chunk, _ := compileChunk(b, "{ let s = 0; let i = 0; while (i < 1000000) { s = s + i; i = i + 1; } }")
	r := codegen.NewRunner(&bytes.Buffer{})
	prog, err := r.Compile(chunk)
	if err != nil {
		b.Fatalf("Compile 失败：%v", err)
	}
	defer prog.Close()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := prog.Run(); err != nil {
			b.Fatalf("Run 失败：%v", err)
		}
	}
}

// M3 性能回归基准：递归 fib(25)（约 24 万次调用）。M3 的调用
// 经 helper 退出由驱动层递归执行，调用开销主导；与 VM 的对照
// 数字记录在 docs/06-native-codegen.md 的 M3 一节。只作回归
// 参照，不设硬性阈值（共享 VM 噪声大）。
const fibBenchSrc = "fn fib(n) { if (n < 2) { return n; } return fib(n - 1) + fib(n - 2); } let r = fib(25);"

func BenchmarkNativeFib25(b *testing.B) {
	chunk, _ := compileChunk(b, fibBenchSrc)
	r := codegen.NewRunner(&bytes.Buffer{})
	prog, err := r.Compile(chunk)
	if err != nil {
		b.Fatalf("Compile 失败：%v", err)
	}
	defer prog.Close()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := prog.Run(); err != nil {
			b.Fatalf("Run 失败：%v", err)
		}
	}
}

func BenchmarkVMFib25(b *testing.B) {
	tokens, _ := lexer.New(fibBenchSrc).Scan()
	stmts, _ := parser.New(tokens).Parse()
	machine := vm.NewVM(&bytes.Buffer{})
	fn, compErrs := compiler.CompileProgram(machine, stmts)
	if len(compErrs) > 0 {
		b.Fatalf("编译错误：%v", compErrs[0])
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := machine.RunScript(fn); err != nil {
			b.Fatalf("RunScript 失败：%v", err)
		}
	}
}
