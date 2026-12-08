//go:build linux && amd64

package test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/OL486/minilang/internal/codegen"
	"github.com/OL486/minilang/internal/compiler"
	"github.com/OL486/minilang/internal/diag"
	"github.com/OL486/minilang/internal/lexer"
	"github.com/OL486/minilang/internal/parser"
	"github.com/OL486/minilang/internal/vm"
)

// 三引擎差分：与 TestDifferentialFuzz 同一批种子程序，native 引擎
// 与 VM 逐字节对比。M3 起生成器切换到含函数/闭包的 program()
//（递归 fib 模板、闭包工厂模板、短路探针 + 随机语句）：全部
// 程序都应可对比，输出逐字节一致、报错与否一致，且运行时错误
// 文案与 VM 逐字一致（native 的诊断与 VM 共用文案模板，这是比
// tree 对比更强的要求）。「暂不支持」跳过计数保留作门禁：
// M3 后应恒为 0。

func runNative(t *testing.T, src string) (string, error) {
	t.Helper()
	stmts, err := parseSource(t, src)
	if err != nil {
		return "", err
	}
	machine := vm.NewVM(&bytes.Buffer{})
	fn, compErrs := compiler.CompileProgram(machine, stmts)
	if len(compErrs) > 0 {
		return "", compErrs[0]
	}
	var out bytes.Buffer
	r := codegen.NewRunner(&out)
	_, err = r.RunChunk(fn.Chunk)
	return out.String(), err
}

func isNativeUnsupported(err error) bool {
	de, ok := err.(*diag.Error)
	return ok && de.Stage == diag.StageCompile && strings.Contains(de.Msg, "native 引擎暂不支持")
}

func TestNativeDifferentialFuzz(t *testing.T) {
	var compared, skipped, bothErr int
	for i := 0; i < differentialPrograms; i++ {
		src := newDiffGen(differentialSeed + int64(i)).program()

		tokens, lexErrs := lexer.New(src).Scan()
		if len(lexErrs) > 0 {
			continue
		}
		if _, parseErrs := parser.New(tokens).Parse(); len(parseErrs) > 0 {
			continue
		}

		gotN, errN := runNative(t, src)
		if isNativeUnsupported(errN) {
			skipped++
			continue
		}
		gotV, errV := runVM(t, src)
		compared++
		if (errN == nil) != (errV == nil) {
			t.Fatalf("程序 #%d：native 与 VM 报错不一致\nnative err: %v\nVM err: %v\n程序:\n%s", i, errN, errV, src)
		}
		if errN != nil {
			bothErr++
			if errN.Error() != errV.Error() {
				t.Fatalf("程序 #%d：错误文案不一致\nnative: %v\nVM: %v\n程序:\n%s", i, errN, errV, src)
			}
			continue
		}
		if gotN != gotV {
			t.Fatalf("程序 #%d：输出不一致\nnative: %q\nVM: %q\n程序:\n%s", i, gotN, gotV, src)
		}
	}
	t.Logf("native 差分：对比 %d 个程序（其中双报错 %d），不支持跳过 %d 个", compared, bothErr, skipped)
	// 覆盖门禁：M3 后全部指令都有翻译，跳过应恒为 0；对比数
	// 下限防生成器漂移导致 native 路径被整体绕开。
	if skipped != 0 {
		t.Fatalf("M3 后不应有不支持跳过，实际跳过 %d 个", skipped)
	}
	if compared < 200 {
		t.Fatalf("native 实际对比的程序只有 %d 个，覆盖不足（跳过 %d）", compared, skipped)
	}
}
