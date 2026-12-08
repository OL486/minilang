// translate.go 是 M1 的 Chunk → 机器码翻译层（2026-12-03）。
//
// 翻译模型：静态栈深度模拟。VM 的操作数栈在编译期就是确定的
// （每条指令的栈效应固定、跳转合并点深度一致），所以翻译时先做
// 一遍深度分析，之后每条字节码的机器码都直接读写固定下标的值槽，
// 运行期不需要栈指针。值槽与 VM 栈槽一一对应：槽 0 是脚本闭包位
// （M1 不用），局部变量在绝对下标槽位，操作数在当前深度对应的槽位。
//
// 值表示：每槽 16 字节（tag u64 + payload u64）。tag 编号：
// 0 nil、1 bool、2 number、3 string。number 的 payload 是 float64
// 位模式；string 的 payload 是 Go 侧字符串表的下标——M1 的原生帧
// 里不出现对象指针，字符串拼接/比较走 helper，GC 的根问题留到 M4
// （届时 helper 退出点就是现成的根扫描点，见下）。
//
// helper 协议：生成代码从不直接 call Go。需要 Go 帮忙时（print、
// 字符串运算、取模），把 helper 号与参数写进 ctx、以 STATUS_HELPER
// 退出；Go 驱动层执行 helper 后按 resume 号重入。这样 Go 帧永远
// 不会出现在生成代码下方，栈增长（morestack）不会穿过未知的
// mmap PC——这是 spike 之后定的安全边界。
//
// 全局变量（M2 内联）：不再走 helper。Runner 给每个全局名分配
// 一个只增不减的下标（与字符串表同理，会话内稳定），ctx 里放
// 全局值数组与 defined 数组的指针，生成代码按下标直读直写；
// 未定义检查读 defined 数组，失败跳错误桩，文案与 VM 逐字一致。
// M1 时全局循环每轮多次 helper 退出、只比 VM 快约 1.2×，内联
// 后这项开销消失（实测见 docs/06-native-codegen.md 的 M2 记录）。
//
// 步数预算：每条字节码指令在机器码入口 dec 一次预算，与 VM 的
// 逐指令计数 1:1 对齐，所以「执行步数超过 N 步」的错误位置与
// VM 完全一致。M2 把计数器从 ctx 内存搬进 r12 寄存器（入口装入、
// helper/错误退出前存回），省掉每条指令的内存读改写，计数语义
// 与位置一致性不变。
//
// 函数调用（M3）：脚本与每个函数各自翻译成一个 Program，调用
// 走 helper 协议由 Go 驱动层递归执行被调 Program（见 runner.go
// 的 frame/runFrame）——生成代码仍不直接 call Go，spike 定的
// 安全边界不变。值表示新增 tag 4（函数）：payload 是 Runner
// 闭包表的下标，与字符串表同一套路。闭包与 upvalue 的运行期
// 状态（捕获的 cell）都在 Go 侧，OP_CLOSURE / OP_CALL /
// upvalue 读写都是 helper 出口；帧的槽位布局与 VM 一致（槽 0
// 是被调闭包、参数在其后），驱动层据此在帧间拷贝参数与返回值。
// 预算跨帧共享同一个计数器（ctx.budget 在帧间传递），调用深度
// 与操作数栈上限（FramesMax / StackMax）的报错位置与文案与 VM
// 逐项对齐：深度由驱动层计数，栈上限由每条 push 指令前的
// 检查钉住（ctx.stackbase 是本帧在 VM 栈模型中的基址）。
// 代价是每次调用一次 helper 退出 + 一次 Go 递归，递归 fib 的
// 调用开销主导总耗时（实测见 docs/06-native-codegen.md 的 M3
// 记录）；native 到 native 的直连调用留给 M4。
package codegen

import (
	"fmt"
	"math"
	"unsafe"

	"github.com/OL486/minilang/internal/vm"
)

// ctx 字段偏移（字节）。ctx 是一块 Go 分配的内存，RBX 恒指向它；
// 字段区之后是值槽区（每槽 16 字节：tag 在 +0，payload 在 +8）。
const (
	offResume     = 0
	offBudget     = 8
	offErrCode    = 16
	offErrOff     = 24
	offErrTagA    = 32
	offErrTagB    = 40
	offErrOp      = 48
	offHelperID   = 56
	offArg0       = 64
	offArg1       = 72
	offArg2       = 80
	offArg3       = 88
	offResTag     = 96
	offResPay     = 104
	offGlobalsPtr = 112 // 全局值数组指针（每全局 tag+payload 两字）
	offGlobalsDef = 120 // defined 数组指针（每全局一字，0/1）
	offErrName    = 128 // 未定义变量错误的名字字符串表下标
	offStackBase  = 136 // 本帧在 VM 栈模型中的槽基址（M3 栈上限检查用）
	ctxHeader     = 144
)

// 生成代码的退出状态（RAX）。
const (
	statusDone   = 0
	statusHelper = 1
	statusError  = 2
)

// 值槽 tag。
const (
	tagNil      = 0
	tagBool     = 1
	tagNumber   = 2
	tagString   = 3
	tagFunction = 4 // payload 是 Runner 闭包表下标（M3）
)

// helper 号（Go 驱动层实现，见 runner.go）。M2 起全局变量内联，
// 不再有全局 helper；编号是二进制内部协议，可直接重排。
const (
	helperPrint        = 1
	helperMod          = 2
	helperConcat       = 3
	helperStrCompare   = 4
	helperStrEqual     = 5
	helperCall         = 6  // OP_CALL：驱动层递归执行被调帧（M3）
	helperClosure      = 7  // OP_CLOSURE：驱动层建闭包并捕获 upvalue（M3）
	helperGetUpvalue   = 8  // OP_GET_UPVALUE（M3）
	helperSetUpvalue   = 9  // OP_SET_UPVALUE（M3）
	helperCloseUpvalue = 10 // OP_CLOSE_UPVALUE（M3）
)

// 原生错误码（Go 驱动层据此格式化与 VM 一致的诊断）。
const (
	errBudget        = 1
	errBinaryType    = 2
	errNegateType    = 3
	errUndefinedGet  = 4
	errUndefinedSet  = 5
	errStackOverflow = 6 // 操作数栈超过 StackMax（M3，文案同 VM）
	errInternal      = 99
)

// Program 是一次翻译的产物：机器码 + 汇编注释 + 值槽数。
// 装入可执行内存与运行由 runner.go 的 Runner.Compile/Program.Run 完成。
type Program struct {
	chunk    *vm.Chunk
	code     []byte
	dump     string
	buf      *Buffer
	maxSlots int

	runner *Runner
	fn     callable // *native.Func，runner.go 填充

	// M3：脚本 Program 持有其 Chunk 树里全部函数的子 Program
	//（函数对象 → 子程序的索引在 Runner.fnProgs）。refs 是引用
	// 本 Program 的存活闭包数：闭包表只增不减，被闭包引用的子
	// Program 必须在会话内保持装入，Close 只释放 refs 为 0 的。
	subs []*Program
	refs int
}

// callable 是已装入可执行内存的机器码句柄（native.Func 实现）。
type callable interface {
	CallPtr(ptr unsafe.Pointer) (int64, error)
	Close() error
}

// instr 是一条已解码的字节码指令。
type instr struct {
	off    int
	op     vm.Op
	arg    int // u8 操作数（常量/槽位下标、argc、upvalue 下标）
	target int // 跳转目标偏移（跳转指令）
	size   int
	fn     *vm.ObjFunction // OP_CLOSURE 的函数常量（解码期校验用）

	resume      int // helper 恢复号（0 = 无 helper 出口）
	resumeLabel int
}

// stubReq 是一条待生成的错误桩：跳过去时把错误码/偏移/标签写进 ctx。
type stubReq struct {
	label   int
	kind    int // errBudget / errBinaryType / errNegateType / errUndefinedGet / errUndefinedSet / errStackOverflow
	off     int
	op      vm.Op
	slotA   int
	slotB   int
	nameIdx int // 未定义变量错误：名字在字符串表的下标
}

type translator struct {
	chunk     *vm.Chunk
	intern    func(string) int
	globalIdx func(string) int
	buf       *Buffer

	entryDepth   int // 入口栈深度：脚本 1（槽 0），函数 1+arity
	upvalueCount int // 本 Chunk 所属函数的 upvalue 数（脚本 0）

	instrs []*instr
	byOff  map[int]*instr
	depth  map[int]int // 指令偏移 → 执行前栈深度（含槽 0）
	maxDep int

	labels      map[int]int // 字节码偏移 → 代码标签
	stubs       []stubReq
	lblEpilogue int
	lblExitErr  int
	lblInternal int
}

// Translate 把一个脚本 Chunk 翻译成机器码。intern 把字符串登记进
// 调用方的字符串表并返回下标（常量字符串与全局名都走它）；
// globalIdx 给全局名分配会话内稳定的下标（只增不减，分配不等于
// 定义——defined 状态由运行期的 defined 数组决定）。
// M3 起全部字节码指令都有翻译（函数调用与闭包走 helper 协议）；
// 未知操作码仍返回错误。
func Translate(chunk *vm.Chunk, intern func(string) int, globalIdx func(string) int) (*Program, error) {
	return translateChunk(chunk, intern, globalIdx, 1, 0)
}

// translateChunk 翻译一个 Chunk。entryDepth 是入口栈深度（脚本 1：
// 槽 0 是脚本闭包位；函数 1+arity：槽 0 是被调闭包、参数已由
// 驱动层填入其后槽位，与 VM 的帧布局一致）。upvalueCount 是
// 本 Chunk 所属函数的 upvalue 数，供 upvalue 指令的下标校验。
func translateChunk(chunk *vm.Chunk, intern func(string) int, globalIdx func(string) int, entryDepth, upvalueCount int) (*Program, error) {
	t := &translator{
		chunk:        chunk,
		intern:       intern,
		globalIdx:    globalIdx,
		buf:          NewBuffer(),
		entryDepth:   entryDepth,
		upvalueCount: upvalueCount,
		byOff:        make(map[int]*instr),
		depth:        make(map[int]int),
		labels:       make(map[int]int),
	}
	if err := t.decode(); err != nil {
		return nil, err
	}
	if err := t.analyzeDepth(); err != nil {
		return nil, err
	}
	if err := t.emit(); err != nil {
		return nil, err
	}
	code, err := t.buf.Bytes()
	if err != nil {
		return nil, err
	}
	dump, err := t.buf.DumpAsm("")
	if err != nil {
		return nil, err
	}
	return &Program{chunk: chunk, code: code, dump: dump, buf: t.buf, maxSlots: t.maxDep}, nil
}

// DumpAsm 返回带注释的汇编文本（--dump-asm 用）。
func (p *Program) DumpAsm() string { return p.dump }

// DumpAsmNamed 返回带名字的汇编文本（与 --dump-bytecode 的标题风格一致）。
func (p *Program) DumpAsmNamed(name string) string {
	s, err := p.buf.DumpAsm(name)
	if err != nil {
		return p.dump
	}
	return s
}

// MaxSlots 返回运行所需的值槽数。
func (p *Program) MaxSlots() int { return p.maxSlots }

// ---- 解码 ----

func (t *translator) decode() error {
	code := t.chunk.Code
	for off := 0; off < len(code); {
		op := vm.Op(code[off])
		in := &instr{off: off, op: op}
		switch op {
		case vm.OpClosure:
			// 布局：[op][常量下标] 后跟 UpvalueCount 对
			// (isLocal, index) 描述，与 VM/反汇编器同一读法；
			// 描述本身运行期由驱动层按偏移重读，翻译期只
			// 需要长度与常量校验。
			if off+1 >= len(code) {
				return fmt.Errorf("codegen: 指令 %s 在偏移 %d 处截断", op, off)
			}
			in.arg = int(code[off+1])
			if in.arg >= len(t.chunk.Constants) {
				return fmt.Errorf("codegen: 偏移 %d 的常量下标 %d 越界", off, in.arg)
			}
			fn, ok := t.chunk.Constants[in.arg].AsObject().(*vm.ObjFunction)
			if !ok {
				return fmt.Errorf("codegen: 偏移 %d 的 OP_CLOSURE 常量不是函数", off)
			}
			in.fn = fn
			in.size = 2 + 2*fn.UpvalueCount
			if off+in.size > len(code) {
				return fmt.Errorf("codegen: 指令 %s 在偏移 %d 处截断", op, off)
			}
		case vm.OpCall, vm.OpGetUpvalue, vm.OpSetUpvalue,
			vm.OpConstant, vm.OpGetLocal, vm.OpSetLocal,
			vm.OpGetGlobal, vm.OpSetGlobal, vm.OpDefineGlobal:
			if off+1 >= len(code) {
				return fmt.Errorf("codegen: 指令 %s 在偏移 %d 处截断", op, off)
			}
			in.arg = int(code[off+1])
			in.size = 2
		case vm.OpJump, vm.OpJumpIfFalse:
			if off+2 >= len(code) {
				return fmt.Errorf("codegen: 指令 %s 在偏移 %d 处截断", op, off)
			}
			u := int(code[off+1])<<8 | int(code[off+2])
			in.target = off + 3 + u
			in.size = 3
		case vm.OpLoop:
			if off+2 >= len(code) {
				return fmt.Errorf("codegen: 指令 %s 在偏移 %d 处截断", op, off)
			}
			u := int(code[off+1])<<8 | int(code[off+2])
			in.target = off + 3 - u
			in.size = 3
		case vm.OpNil, vm.OpTrue, vm.OpFalse, vm.OpPop,
			vm.OpEqual, vm.OpGreater, vm.OpGreaterEqual, vm.OpLess, vm.OpLessEqual,
			vm.OpAdd, vm.OpSubtract, vm.OpMultiply, vm.OpDivide, vm.OpModulo,
			vm.OpNot, vm.OpNegate, vm.OpPrint, vm.OpReturn, vm.OpCloseUpvalue:
			in.size = 1
		default:
			return fmt.Errorf("codegen: 未知操作码 %d（偏移 %d）", byte(op), off)
		}
		t.instrs = append(t.instrs, in)
		t.byOff[off] = in
		off += in.size
	}
	if len(t.instrs) == 0 {
		return fmt.Errorf("codegen: 空 Chunk")
	}
	// 跳转目标必须落在指令边界上。
	for _, in := range t.instrs {
		switch in.op {
		case vm.OpJump, vm.OpJumpIfFalse, vm.OpLoop:
			if _, ok := t.byOff[in.target]; !ok {
				return fmt.Errorf("codegen: 偏移 %d 的跳转目标 %d 不是指令边界", in.off, in.target)
			}
		}
	}
	// 预分配：跳转目标标签、helper 恢复号、公共出口标签。
	t.labels[0] = t.buf.Label()
	for _, in := range t.instrs {
		switch in.op {
		case vm.OpJump, vm.OpJumpIfFalse, vm.OpLoop:
			if _, ok := t.labels[in.target]; !ok {
				t.labels[in.target] = t.buf.Label()
			}
		}
	}
	resume := 0
	for _, in := range t.instrs {
		if needsHelper(in.op) {
			resume++
			in.resume = resume
			in.resumeLabel = t.buf.Label()
		}
	}
	t.lblEpilogue = t.buf.Label()
	t.lblExitErr = t.buf.Label()
	t.lblInternal = t.buf.Label()
	return nil
}

// needsHelper 报告该指令是否有 helper 出口（哪怕只在某条类型路径上）。
// M2 起全局变量内联，不再需要 helper 出口；M3 的调用/闭包/upvalue
// 指令全部走 helper（驱动层持有闭包与 cell 状态）。
func needsHelper(op vm.Op) bool {
	switch op {
	case vm.OpPrint,
		vm.OpModulo, vm.OpAdd, vm.OpEqual,
		vm.OpGreater, vm.OpGreaterEqual, vm.OpLess, vm.OpLessEqual,
		vm.OpCall, vm.OpClosure,
		vm.OpGetUpvalue, vm.OpSetUpvalue, vm.OpCloseUpvalue:
		return true
	}
	return false
}

// ---- 栈深度分析 ----

func stackEffect(in *instr) int {
	switch in.op {
	case vm.OpConstant, vm.OpNil, vm.OpTrue, vm.OpFalse, vm.OpGetLocal, vm.OpGetGlobal,
		vm.OpClosure, vm.OpGetUpvalue:
		return 1
	case vm.OpPop, vm.OpPrint, vm.OpDefineGlobal, vm.OpCloseUpvalue,
		vm.OpEqual, vm.OpGreater, vm.OpGreaterEqual, vm.OpLess, vm.OpLessEqual,
		vm.OpAdd, vm.OpSubtract, vm.OpMultiply, vm.OpDivide, vm.OpModulo:
		return -1
	case vm.OpCall:
		// 弹出被调者与 argc 个参数、压入 1 个返回值：净 -argc。
		return -in.arg
	default:
		return 0
	}
}

func (t *translator) successors(in *instr) []*instr {
	next := t.byOff[in.off+in.size]
	switch in.op {
	case vm.OpReturn:
		return nil
	case vm.OpJump, vm.OpLoop:
		return []*instr{t.byOff[in.target]}
	case vm.OpJumpIfFalse:
		return []*instr{next, t.byOff[in.target]}
	default:
		if next == nil {
			return nil
		}
		return []*instr{next}
	}
}

func (t *translator) analyzeDepth() error {
	// 入口深度：脚本 1（槽 0 是脚本闭包位）；函数 1+arity
	//（槽 0 是被调闭包、参数由驱动层填入），与 VM 的帧布局一致。
	t.depth[0] = t.entryDepth
	work := []*instr{t.instrs[0]}
	for len(work) > 0 {
		in := work[len(work)-1]
		work = work[:len(work)-1]
		d := t.depth[in.off]
		if err := t.checkOperands(in, d); err != nil {
			return err
		}
		nd := d + stackEffect(in)
		if nd > t.maxDep {
			t.maxDep = nd
		}
		for _, s := range t.successors(in) {
			if prev, ok := t.depth[s.off]; ok {
				if prev != nd {
					return fmt.Errorf("codegen: 偏移 %d 处栈深度不一致（%d 与 %d），编译器生成的字节码有误", s.off, prev, nd)
				}
				continue
			}
			t.depth[s.off] = nd
			work = append(work, s)
		}
	}
	if t.maxDep < 1 {
		t.maxDep = 1
	}
	return nil
}

// checkOperands 校验指令在深度 d 下操作数足够、槽位在活区内。
// 这些是编译器不变量的防御性复查：违反意味着字节码本身有误，
// 宁可在翻译期报错，也不能生成读写错槽的机器码。
func (t *translator) checkOperands(in *instr, d int) error {
	need := func(n int) error {
		if d < n {
			return fmt.Errorf("codegen: 偏移 %d 的 %s 需要深度 ≥ %d，实际 %d", in.off, in.op, n, d)
		}
		return nil
	}
	switch in.op {
	case vm.OpEqual, vm.OpGreater, vm.OpGreaterEqual, vm.OpLess, vm.OpLessEqual,
		vm.OpAdd, vm.OpSubtract, vm.OpMultiply, vm.OpDivide, vm.OpModulo:
		// 两个操作数在槽 d-2、d-1，且不能是槽 0（帧的闭包位）。
		return need(3)
	case vm.OpPop, vm.OpPrint, vm.OpDefineGlobal, vm.OpSetGlobal,
		vm.OpNot, vm.OpNegate, vm.OpJumpIfFalse, vm.OpReturn,
		vm.OpCloseUpvalue:
		return need(2)
	case vm.OpCall:
		// 被调者在槽 d-argc-1，须在帧的闭包位之上。
		return need(in.arg + 2)
	case vm.OpGetUpvalue:
		if err := need(1); err != nil {
			return err
		}
		if in.arg >= t.upvalueCount {
			return fmt.Errorf("codegen: 偏移 %d 的 %s 访问 upvalue %d，但本函数只有 %d 个", in.off, in.op, in.arg, t.upvalueCount)
		}
	case vm.OpSetUpvalue:
		if err := need(2); err != nil {
			return err
		}
		if in.arg >= t.upvalueCount {
			return fmt.Errorf("codegen: 偏移 %d 的 %s 访问 upvalue %d，但本函数只有 %d 个", in.off, in.op, in.arg, t.upvalueCount)
		}
	case vm.OpGetLocal, vm.OpSetLocal:
		if err := need(1); err != nil {
			return err
		}
		if in.arg >= d {
			return fmt.Errorf("codegen: 偏移 %d 的 %s 访问槽 %d，但当前深度只有 %d", in.off, in.op, in.arg, d)
		}
	}
	return nil
}

// ---- 机器码生成 ----

func slotTag(i int) int32 { return int32(ctxHeader + i*16) }
func slotPay(i int) int32 { return int32(ctxHeader + i*16 + 8) }

func (t *translator) mark(s string) { t.buf.Mark(s) }

func (t *translator) emit() error {
	t.emitEntry()
	for _, in := range t.instrs {
		if err := t.emitInstr(in); err != nil {
			return err
		}
	}
	t.emitStubs()
	// 公共出口：错误状态与正常返回共用尾声。
	t.buf.Bind(t.lblExitErr)
	t.mark("mov [ctx.budget], r12  ; 存回预算（错误后运行结束，存回只为状态完整）")
	t.buf.MovMemRbxR12(offBudget)
	t.mark("mov eax, 2  ; STATUS_ERROR")
	t.buf.MovEaxImm32(statusError)
	t.mark("jmp epilogue")
	t.buf.Jmp(t.lblEpilogue)
	t.buf.Bind(t.lblInternal)
	t.mark("mov qword [ctx.errcode], 99  ; 内部错误")
	t.buf.MovMemRbxImm32(offErrCode, errInternal)
	t.mark("jmp exit_error")
	t.buf.Jmp(t.lblExitErr)
	t.buf.Bind(t.lblEpilogue)
	t.mark("epilogue: add rsp, 16")
	t.buf.AddRspImm32(16)
	t.mark("pop r15")
	t.buf.PopR15()
	t.mark("pop r14")
	t.buf.PopR14()
	t.mark("pop r13")
	t.buf.PopR13()
	t.mark("pop r12")
	t.buf.PopR12()
	t.mark("pop rbx")
	t.buf.PopRbx()
	t.mark("pop rbp")
	t.buf.PopRbp()
	t.mark("ret")
	t.buf.Ret()
	return nil
}

func (t *translator) emitEntry() {
	b := t.buf
	t.mark("; entry: 保存 callee-saved（含 Go 的 g=r14），rbx=ctx，按 resume 分派")
	t.mark("push rbp")
	b.PushRbp()
	t.mark("push rbx")
	b.PushRbx()
	t.mark("push r12")
	b.PushR12()
	t.mark("push r13")
	b.PushR13()
	t.mark("push r14  ; Go 的 g，生成代码不用但必须原样恢复")
	b.PushR14()
	t.mark("push r15")
	b.PushR15()
	t.mark("sub rsp, 16  ; 帧调整用 16 的倍数（入口对齐不保证，M1 不用对齐 SSE）")
	b.SubRspImm32(16)
	t.mark("mov rbx, rdi  ; rbx = ctx")
	b.MovRbxRdi()
	t.mark("mov r12, [ctx.budget]  ; 预算装入寄存器（M2：dec r12 代替内存 dec）")
	b.MovR12MemRbx(offBudget)
	t.mark("mov rax, [ctx.resume]")
	b.MovRaxMemRbx(offResume)
	t.mark("test rax, rax")
	b.TestRaxRax()
	t.mark("jz L0  ; 首次进入")
	b.Je(t.labels[0])
	for _, in := range t.instrs {
		if in.resume == 0 {
			continue
		}
		t.mark(fmt.Sprintf("cmp rax, %d", in.resume))
		b.CmpRaxImm32(int32(in.resume))
		t.mark(fmt.Sprintf("je resume_%d", in.resume))
		b.Je(in.resumeLabel)
	}
	t.mark("jmp internal_error  ; resume 号越界")
	b.Jmp(t.lblInternal)
}

// chargeBudget 在每条字节码入口扣一次步数预算，与 VM 逐指令计数对齐。
// M2 起预算在 r12 里：dec r12 与内存 dec 的语义（扣到负数报错、
// 报错位置逐指令对齐）完全一致，只是少一次内存读改写。
func (t *translator) chargeBudget(in *instr) {
	lbl := t.buf.Label()
	t.stubs = append(t.stubs, stubReq{label: lbl, kind: errBudget, off: in.off})
	t.mark("dec r12  ; 步数预算")
	t.buf.DecR12()
	t.mark("js budget_error")
	t.buf.Js(lbl)
}

// stackCheck 在 push 类指令前检查 VM 栈上限：VM 的 push 在
// sp >= StackMax 时 panic，sp = 本帧基址 + 当前深度 d；等价
// 条件是基址 >= StackMax-d。基址由驱动层按 VM 的 slotBase
// 公式算出并写入 ctx.stackbase（脚本帧为 0）。报错位置与
// VM 的 panic 恢复位置一致（本条指令）。
func (t *translator) stackCheck(in *instr, d int) {
	lbl := t.buf.Label()
	t.stubs = append(t.stubs, stubReq{label: lbl, kind: errStackOverflow, off: in.off})
	t.mark("mov rax, [ctx.stackbase]  ; 栈上限检查")
	t.buf.MovRaxMemRbx(offStackBase)
	t.mark(fmt.Sprintf("cmp rax, %d  ; StackMax - 深度%d", vm.StackMax-d, d))
	t.buf.CmpRaxImm32(int32(vm.StackMax - d))
	t.mark("jae stack_overflow")
	t.buf.Jae(lbl)
}

func (t *translator) binaryStub(in *instr, slotA, slotB int) int {
	lbl := t.buf.Label()
	t.stubs = append(t.stubs, stubReq{label: lbl, kind: errBinaryType, off: in.off, op: in.op, slotA: slotA, slotB: slotB})
	return lbl
}

func (t *translator) negateStub(in *instr, slot int) int {
	lbl := t.buf.Label()
	t.stubs = append(t.stubs, stubReq{label: lbl, kind: errNegateType, off: in.off, slotA: slot})
	return lbl
}

// undefinedStub 生成未定义变量错误桩（kind 为 errUndefinedGet/Set）。
func (t *translator) undefinedStub(in *instr, kind int, nameIdx int) int {
	lbl := t.buf.Label()
	t.stubs = append(t.stubs, stubReq{label: lbl, kind: kind, off: in.off, nameIdx: nameIdx})
	return lbl
}

func (t *translator) emitStubs() {
	b := t.buf
	for _, s := range t.stubs {
		b.Bind(s.label)
		switch s.kind {
		case errBudget:
			t.mark(fmt.Sprintf("budget_error@%d: mov qword [ctx.errcode], 1", s.off))
			b.MovMemRbxImm32(offErrCode, errBudget)
			t.mark(fmt.Sprintf("mov qword [ctx.erroff], %d", s.off))
			b.MovMemRbxImm32(offErrOff, int32(s.off))
		case errBinaryType:
			t.mark(fmt.Sprintf("type_error@%d: mov rax, [slot%d.tag]", s.off, s.slotA))
			b.MovRaxMemRbx(slotTag(s.slotA))
			t.mark("mov [ctx.errtaga], rax")
			b.MovMemRbxRax(offErrTagA)
			t.mark(fmt.Sprintf("mov rax, [slot%d.tag]", s.slotB))
			b.MovRaxMemRbx(slotTag(s.slotB))
			t.mark("mov [ctx.errtagb], rax")
			b.MovMemRbxRax(offErrTagB)
			t.mark(fmt.Sprintf("mov qword [ctx.errop], %d  ; %s", byte(s.op), s.op))
			b.MovMemRbxImm32(offErrOp, int32(byte(s.op)))
			t.mark(fmt.Sprintf("mov qword [ctx.erroff], %d", s.off))
			b.MovMemRbxImm32(offErrOff, int32(s.off))
			t.mark("mov qword [ctx.errcode], 2")
			b.MovMemRbxImm32(offErrCode, errBinaryType)
		case errNegateType:
			t.mark(fmt.Sprintf("negate_error@%d: mov rax, [slot%d.tag]", s.off, s.slotA))
			b.MovRaxMemRbx(slotTag(s.slotA))
			t.mark("mov [ctx.errtaga], rax")
			b.MovMemRbxRax(offErrTagA)
			t.mark(fmt.Sprintf("mov qword [ctx.erroff], %d", s.off))
			b.MovMemRbxImm32(offErrOff, int32(s.off))
			t.mark("mov qword [ctx.errcode], 3")
			b.MovMemRbxImm32(offErrCode, errNegateType)
		case errUndefinedGet, errUndefinedSet:
			t.mark(fmt.Sprintf("undefined_error@%d: mov qword [ctx.errname], %d", s.off, s.nameIdx))
			b.MovMemRbxImm32(offErrName, int32(s.nameIdx))
			t.mark(fmt.Sprintf("mov qword [ctx.erroff], %d", s.off))
			b.MovMemRbxImm32(offErrOff, int32(s.off))
			t.mark(fmt.Sprintf("mov qword [ctx.errcode], %d", s.kind))
			b.MovMemRbxImm32(offErrCode, int32(s.kind))
		case errStackOverflow:
			t.mark(fmt.Sprintf("stack_overflow@%d: mov qword [ctx.erroff], %d", s.off, s.off))
			b.MovMemRbxImm32(offErrOff, int32(s.off))
			t.mark(fmt.Sprintf("mov qword [ctx.errcode], %d", errStackOverflow))
			b.MovMemRbxImm32(offErrCode, errStackOverflow)
		}
		t.mark("jmp exit_error")
		b.Jmp(t.lblExitErr)
	}
}

// storeImm 把 (tag, payload 立即数) 写进槽 i。
func (t *translator) storeImm(i int, tag uint64, pay uint64) {
	b := t.buf
	t.mark(fmt.Sprintf("mov qword [slot%d.tag], %d", i, tag))
	b.MovMemRbxImm32(slotTag(i), int32(tag))
	if pay <= math.MaxInt32 {
		t.mark(fmt.Sprintf("mov qword [slot%d.pay], %d", i, pay))
		b.MovMemRbxImm32(slotPay(i), int32(pay))
	} else {
		t.mark(fmt.Sprintf("mov rax, %#x", pay))
		b.MovRaxImm64(pay)
		t.mark(fmt.Sprintf("mov [slot%d.pay], rax", i))
		b.MovMemRbxRax(slotPay(i))
	}
}

// copySlot 把槽 src 复制到槽 dst。
func (t *translator) copySlot(dst, src int) {
	b := t.buf
	t.mark(fmt.Sprintf("mov rax, [slot%d.tag]", src))
	b.MovRaxMemRbx(slotTag(src))
	t.mark(fmt.Sprintf("mov [slot%d.tag], rax", dst))
	b.MovMemRbxRax(slotTag(dst))
	t.mark(fmt.Sprintf("mov rax, [slot%d.pay]", src))
	b.MovRaxMemRbx(slotPay(src))
	t.mark(fmt.Sprintf("mov [slot%d.pay], rax", dst))
	b.MovMemRbxRax(slotPay(dst))
}

// argImm 把立即数写进 ctx 的第 n 个参数字。
func (t *translator) argImm(n int, v int32, note string) {
	off := int32(offArg0 + n*8)
	t.mark(fmt.Sprintf("mov qword [ctx.arg%d], %d  ; %s", n, v, note))
	t.buf.MovMemRbxImm32(off, v)
}

// argSlot 把槽的某个字（disp）写进 ctx 的第 n 个参数字。
func (t *translator) argSlot(n int, disp int32, note string) {
	off := int32(offArg0 + n*8)
	t.mark(fmt.Sprintf("mov rax, [rbx+%d]  ; %s", disp, note))
	t.buf.MovRaxMemRbx(disp)
	t.mark(fmt.Sprintf("mov [ctx.arg%d], rax", n))
	t.buf.MovMemRbxRax(off)
}

// helperExit 以 STATUS_HELPER 退出并绑定恢复点。参数须已写好。
// 退出前把 r12 里的预算存回 ctx，重入时入口再装回——预算跨
// helper 退出连续计数，与 VM 的单趟计数一致。
func (t *translator) helperExit(in *instr, helper int) {
	b := t.buf
	t.mark("mov [ctx.budget], r12  ; 存回预算供重入")
	b.MovMemRbxR12(offBudget)
	t.mark(fmt.Sprintf("mov qword [ctx.helper], %d", helper))
	b.MovMemRbxImm32(offHelperID, int32(helper))
	t.mark(fmt.Sprintf("mov qword [ctx.resume], %d", in.resume))
	b.MovMemRbxImm32(offResume, int32(in.resume))
	t.mark("mov eax, 1  ; STATUS_HELPER")
	b.MovEaxImm32(statusHelper)
	t.mark("jmp epilogue")
	b.Jmp(t.lblEpilogue)
	b.Bind(in.resumeLabel)
	t.mark(fmt.Sprintf("resume_%d:", in.resume))
}

// loadRes 把 ctx 的结果字读进槽 i（helper 返回值）。
func (t *translator) loadRes(i int, withTag bool) {
	b := t.buf
	if withTag {
		t.mark("mov rax, [ctx.restag]")
		b.MovRaxMemRbx(offResTag)
		t.mark(fmt.Sprintf("mov [slot%d.tag], rax", i))
		b.MovMemRbxRax(slotTag(i))
	}
	t.mark("mov rax, [ctx.respay]")
	b.MovRaxMemRbx(offResPay)
	t.mark(fmt.Sprintf("mov [slot%d.pay], rax", i))
	b.MovMemRbxRax(slotPay(i))
}

// globalRef 解析全局指令的名字常量，返回名字在字符串表的下标
// （错误文案用）与全局下标（内联访问用）。全局下标在翻译期分配、
// 会话内稳定；分配不等于定义，defined 状态运行期才定。
func (t *translator) globalRef(in *instr) (nameIdx int, gIdx int, err error) {
	if in.arg >= len(t.chunk.Constants) {
		return 0, 0, fmt.Errorf("codegen: 偏移 %d 的常量下标 %d 越界", in.off, in.arg)
	}
	s := t.chunk.Constants[in.arg].AsString()
	if s == nil {
		return 0, 0, fmt.Errorf("codegen: 偏移 %d 的全局名常量不是字符串", in.off)
	}
	return t.intern(s.Chars), t.globalIdx(s.Chars), nil
}

// checkDefined 生成未定义检查：defined[gIdx] 为 0 时跳错误桩。
func (t *translator) checkDefined(in *instr, kind int, nameIdx int, gIdx int) {
	b := t.buf
	stub := t.undefinedStub(in, kind, nameIdx)
	t.mark("mov rax, [ctx.globalsdef]")
	b.MovRaxMemRbx(offGlobalsDef)
	t.mark(fmt.Sprintf("cmp qword [rax+%d], 0  ; defined[%d]", gIdx*8, gIdx))
	b.CmpMemRaxDispImm8(int32(gIdx*8), 0)
	t.mark("je undefined_error")
	b.Je(stub)
}

// storeGlobal 把槽 slot 的 (tag, payload) 写进全局 gIdx。
func (t *translator) storeGlobal(gIdx int, slot int) {
	b := t.buf
	t.mark("mov rax, [ctx.globals]")
	b.MovRaxMemRbx(offGlobalsPtr)
	t.mark(fmt.Sprintf("mov rcx, [slot%d.tag]", slot))
	b.MovRcxMemRbx(slotTag(slot))
	t.mark(fmt.Sprintf("mov [rax+%d], rcx  ; globals[%d].tag", gIdx*16, gIdx))
	b.MovMemRaxDispRcx(int32(gIdx * 16))
	t.mark(fmt.Sprintf("mov rcx, [slot%d.pay]", slot))
	b.MovRcxMemRbx(slotPay(slot))
	t.mark(fmt.Sprintf("mov [rax+%d], rcx  ; globals[%d].pay", gIdx*16+8, gIdx))
	b.MovMemRaxDispRcx(int32(gIdx*16 + 8))
}

func (t *translator) emitInstr(in *instr) error {
	b := t.buf
	if lbl, ok := t.labels[in.off]; ok {
		b.Bind(lbl)
	}
	d, reachable := t.depth[in.off]
	if !reachable {
		// 不可达指令（return 之后等）：生成陷阱，永不执行。
		// resume 标签仍要绑定（入口分派引用它），指向同一陷阱。
		if in.resumeLabel != 0 {
			b.Bind(in.resumeLabel)
		}
		t.mark(fmt.Sprintf("; %04d %s（不可达）", in.off, in.op))
		t.mark("jmp internal_error")
		b.Jmp(t.lblInternal)
		return nil
	}
	t.mark(fmt.Sprintf("; %04d %s", in.off, in.op))
	t.chargeBudget(in)

	switch in.op {
	case vm.OpConstant:
		t.stackCheck(in, d)
		return t.emitConstant(in, d)
	case vm.OpNil:
		t.stackCheck(in, d)
		t.storeImm(d, tagNil, 0)
	case vm.OpTrue:
		t.stackCheck(in, d)
		t.storeImm(d, tagBool, 1)
	case vm.OpFalse:
		t.stackCheck(in, d)
		t.storeImm(d, tagBool, 0)
	case vm.OpPop:
		t.mark("; pop（静态深度 -1，无机器码）")
	case vm.OpGetLocal:
		t.stackCheck(in, d)
		t.copySlot(d, in.arg)
	case vm.OpSetLocal:
		t.copySlot(in.arg, d-1)
	case vm.OpDefineGlobal:
		// 定义不报错，名字下标只在读/写未定义时用。
		_, gIdx, err := t.globalRef(in)
		if err != nil {
			return err
		}
		t.storeGlobal(gIdx, d-1)
		t.mark("mov rax, [ctx.globalsdef]")
		b.MovRaxMemRbx(offGlobalsDef)
		t.mark(fmt.Sprintf("mov qword [rax+%d], 1  ; defined[%d] = 1", gIdx*8, gIdx))
		b.MovMemRaxDispImm32(int32(gIdx*8), 1)
	case vm.OpGetGlobal:
		t.stackCheck(in, d)
		nameIdx, gIdx, err := t.globalRef(in)
		if err != nil {
			return err
		}
		t.checkDefined(in, errUndefinedGet, nameIdx, gIdx)
		t.mark("mov rax, [ctx.globals]")
		b.MovRaxMemRbx(offGlobalsPtr)
		t.mark(fmt.Sprintf("mov rcx, [rax+%d]  ; globals[%d].tag", gIdx*16, gIdx))
		b.MovRcxMemRaxDisp(int32(gIdx * 16))
		t.mark(fmt.Sprintf("mov [slot%d.tag], rcx", d))
		b.MovMemRbxRcx(slotTag(d))
		t.mark(fmt.Sprintf("mov rcx, [rax+%d]  ; globals[%d].pay", gIdx*16+8, gIdx))
		b.MovRcxMemRaxDisp(int32(gIdx*16 + 8))
		t.mark(fmt.Sprintf("mov [slot%d.pay], rcx", d))
		b.MovMemRbxRcx(slotPay(d))
	case vm.OpSetGlobal:
		nameIdx, gIdx, err := t.globalRef(in)
		if err != nil {
			return err
		}
		t.checkDefined(in, errUndefinedSet, nameIdx, gIdx)
		t.storeGlobal(gIdx, d-1)
	case vm.OpPrint:
		t.argSlot(0, slotTag(d-1), "值 tag")
		t.argSlot(1, slotPay(d-1), "值 payload")
		t.helperExit(in, helperPrint)
	case vm.OpClosure:
		// 驱动层按偏移重读常量下标与 upvalue 描述，建闭包并
		// 捕获；结果（tagFunction + 闭包表下标）写回槽 d。
		t.stackCheck(in, d)
		t.argImm(0, int32(in.off), "OP_CLOSURE 字节码偏移")
		t.helperExit(in, helperClosure)
		t.loadRes(d, true)
	case vm.OpCall:
		// 驱动层读被调者槽与参数槽，校验后递归执行被调帧；
		// 返回值写回被调者槽（深度随之 -argc）。
		t.argImm(0, int32(in.arg), "argc")
		t.argImm(1, int32(in.off), "OP_CALL 字节码偏移（错误位置）")
		t.argImm(2, int32(d-in.arg-1), "被调者槽")
		t.argImm(3, int32(d), "调用前深度（算被调帧基址）")
		t.helperExit(in, helperCall)
		t.loadRes(d-in.arg-1, true)
	case vm.OpGetUpvalue:
		t.stackCheck(in, d)
		t.argImm(0, int32(in.arg), "upvalue 下标")
		t.helperExit(in, helperGetUpvalue)
		t.loadRes(d, true)
	case vm.OpSetUpvalue:
		t.argImm(0, int32(in.arg), "upvalue 下标")
		t.argSlot(1, slotTag(d-1), "值 tag")
		t.argSlot(2, slotPay(d-1), "值 payload")
		t.helperExit(in, helperSetUpvalue)
	case vm.OpCloseUpvalue:
		t.argImm(0, int32(d-1), "关闭槽位下限")
		t.helperExit(in, helperCloseUpvalue)
	case vm.OpJump:
		t.mark(fmt.Sprintf("jmp L%d", in.target))
		b.Jmp(t.labels[in.target])
	case vm.OpLoop:
		t.mark(fmt.Sprintf("jmp L%d  ; 循环回边", in.target))
		b.Jmp(t.labels[in.target])
	case vm.OpJumpIfFalse:
		t.emitJumpIfFalse(in, d)
	case vm.OpReturn:
		t.mark("mov rax, [slot" + itoa(d-1) + ".tag]")
		b.MovRaxMemRbx(slotTag(d - 1))
		t.mark("mov [ctx.restag], rax")
		b.MovMemRbxRax(offResTag)
		t.mark("mov rax, [slot" + itoa(d-1) + ".pay]")
		b.MovRaxMemRbx(slotPay(d - 1))
		t.mark("mov [ctx.respay], rax")
		b.MovMemRbxRax(offResPay)
		// M3：预算存回 ctx——被调帧返回后驱动层据此把剩余
		// 预算交还调用帧，跨帧计数与 VM 的单趟计数一致。
		t.mark("mov [ctx.budget], r12  ; 存回预算供调用帧续用")
		b.MovMemRbxR12(offBudget)
		t.mark("mov eax, 0  ; STATUS_DONE")
		b.MovEaxImm32(statusDone)
		t.mark("jmp epilogue")
		b.Jmp(t.lblEpilogue)
	case vm.OpNegate:
		s := d - 1
		stub := t.negateStub(in, s)
		t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 2", s))
		b.CmpMemRbxImm8(slotTag(s), tagNumber)
		t.mark("jne negate_error")
		b.Jne(stub)
		t.mark(fmt.Sprintf("movsd xmm0, [slot%d.pay]", s))
		b.MovsdXmm0MemRbx(slotPay(s))
		t.mark("mov rax, 0x8000000000000000  ; 符号掩码")
		b.MovRaxImm64(0x8000000000000000)
		t.mark("movq xmm1, rax")
		b.MovqXmm1Rax()
		t.mark("xorps xmm0, xmm1  ; 取负（含 -0.0 的符号）")
		b.XorpsXmm0Xmm1()
		t.mark(fmt.Sprintf("movsd [slot%d.pay], xmm0", s))
		b.MovsdMemRbxXmm0(slotPay(s))
	case vm.OpNot:
		s := d - 1
		lTrue := b.Label()
		lFalse := b.Label()
		lDone := b.Label()
		t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 0", s))
		b.CmpMemRbxImm8(slotTag(s), tagNil)
		t.mark("je not_true  ; nil 为假")
		b.Je(lTrue)
		t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 1", s))
		b.CmpMemRbxImm8(slotTag(s), tagBool)
		t.mark("jne not_false  ; 非 nil/bool 皆真")
		b.Jne(lFalse)
		t.mark(fmt.Sprintf("cmp qword [slot%d.pay], 0", s))
		b.CmpMemRbxImm8(slotPay(s), 0)
		t.mark("je not_true")
		b.Je(lTrue)
		b.Bind(lFalse)
		t.mark(fmt.Sprintf("mov qword [slot%d.pay], 0", s))
		b.MovMemRbxImm32(slotPay(s), 0)
		t.mark("jmp not_done")
		b.Jmp(lDone)
		b.Bind(lTrue)
		t.mark(fmt.Sprintf("mov qword [slot%d.pay], 1", s))
		b.MovMemRbxImm32(slotPay(s), 1)
		b.Bind(lDone)
		t.mark(fmt.Sprintf("mov qword [slot%d.tag], 1", s))
		b.MovMemRbxImm32(slotTag(s), tagBool)
	case vm.OpAdd:
		t.emitAdd(in, d)
	case vm.OpSubtract, vm.OpMultiply, vm.OpDivide:
		t.emitArith(in, d)
	case vm.OpModulo:
		a, bb := d-2, d-1
		stub := t.binaryStub(in, a, bb)
		t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 2", a))
		b.CmpMemRbxImm8(slotTag(a), tagNumber)
		t.mark("jne type_error")
		b.Jne(stub)
		t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 2", bb))
		b.CmpMemRbxImm8(slotTag(bb), tagNumber)
		t.mark("jne type_error")
		b.Jne(stub)
		t.argSlot(0, slotPay(a), "左操作数位模式")
		t.argSlot(1, slotPay(bb), "右操作数位模式")
		t.helperExit(in, helperMod)
		t.loadRes(a, false)
	case vm.OpEqual:
		t.emitEqual(in, d)
	case vm.OpGreater, vm.OpGreaterEqual, vm.OpLess, vm.OpLessEqual:
		t.emitCompare(in, d)
	default:
		return fmt.Errorf("codegen: 未处理的指令 %s（偏移 %d）", in.op, in.off)
	}
	return nil
}

func itoa(i int) string { return fmt.Sprintf("%d", i) }

func (t *translator) emitConstant(in *instr, d int) error {
	if in.arg >= len(t.chunk.Constants) {
		return fmt.Errorf("codegen: 偏移 %d 的常量下标 %d 越界", in.off, in.arg)
	}
	v := t.chunk.Constants[in.arg]
	switch {
	case v.IsNumber():
		t.storeImm(d, tagNumber, math.Float64bits(v.AsNumber()))
	case v.IsString():
		t.storeImm(d, tagString, uint64(t.intern(v.AsString().Chars)))
	case v.IsBool():
		pay := uint64(0)
		if v.AsBool() {
			pay = 1
		}
		t.storeImm(d, tagBool, pay)
	case v.IsNil():
		t.storeImm(d, tagNil, 0)
	default:
		return fmt.Errorf("codegen: 偏移 %d 的常量不是 M1 支持的值（函数常量应走 OP_CLOSURE）", in.off)
	}
	return nil
}

func (t *translator) emitJumpIfFalse(in *instr, d int) {
	b := t.buf
	s := d - 1
	target := t.labels[in.target]
	lNext := b.Label()
	t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 0", s))
	b.CmpMemRbxImm8(slotTag(s), tagNil)
	t.mark(fmt.Sprintf("je L%d  ; nil 为假", in.target))
	b.Je(target)
	t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 1", s))
	b.CmpMemRbxImm8(slotTag(s), tagBool)
	t.mark("jne next  ; 非 nil/bool 皆真")
	b.Jne(lNext)
	t.mark(fmt.Sprintf("cmp qword [slot%d.pay], 0", s))
	b.CmpMemRbxImm8(slotPay(s), 0)
	t.mark(fmt.Sprintf("je L%d", in.target))
	b.Je(target)
	b.Bind(lNext)
}

// emitArith 翻译 -, *, /（纯 number，IEEE 语义与 Go float64 一致）。
func (t *translator) emitArith(in *instr, d int) {
	b := t.buf
	a, bb := d-2, d-1
	stub := t.binaryStub(in, a, bb)
	t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 2", a))
	b.CmpMemRbxImm8(slotTag(a), tagNumber)
	t.mark("jne type_error")
	b.Jne(stub)
	t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 2", bb))
	b.CmpMemRbxImm8(slotTag(bb), tagNumber)
	t.mark("jne type_error")
	b.Jne(stub)
	t.mark(fmt.Sprintf("movsd xmm0, [slot%d.pay]", a))
	b.MovsdXmm0MemRbx(slotPay(a))
	switch in.op {
	case vm.OpSubtract:
		t.mark(fmt.Sprintf("subsd xmm0, [slot%d.pay]", bb))
		b.SubsdXmm0MemRbx(slotPay(bb))
	case vm.OpMultiply:
		t.mark(fmt.Sprintf("mulsd xmm0, [slot%d.pay]", bb))
		b.MulsdXmm0MemRbx(slotPay(bb))
	case vm.OpDivide:
		t.mark(fmt.Sprintf("divsd xmm0, [slot%d.pay]  ; 除零得 ±Inf，不报错", bb))
		b.DivsdXmm0MemRbx(slotPay(bb))
	}
	t.mark(fmt.Sprintf("movsd [slot%d.pay], xmm0", a))
	b.MovsdMemRbxXmm0(slotPay(a))
}

func (t *translator) emitAdd(in *instr, d int) {
	b := t.buf
	a, bb := d-2, d-1
	stub := t.binaryStub(in, a, bb)
	lTryStr := b.Label()
	lDone := b.Label()
	t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 2", a))
	b.CmpMemRbxImm8(slotTag(a), tagNumber)
	t.mark("jne try_string")
	b.Jne(lTryStr)
	t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 2", bb))
	b.CmpMemRbxImm8(slotTag(bb), tagNumber)
	t.mark("jne type_error")
	b.Jne(stub)
	t.mark(fmt.Sprintf("movsd xmm0, [slot%d.pay]", a))
	b.MovsdXmm0MemRbx(slotPay(a))
	t.mark(fmt.Sprintf("addsd xmm0, [slot%d.pay]", bb))
	b.AddsdXmm0MemRbx(slotPay(bb))
	t.mark(fmt.Sprintf("movsd [slot%d.pay], xmm0", a))
	b.MovsdMemRbxXmm0(slotPay(a))
	t.mark("jmp add_done")
	b.Jmp(lDone)
	b.Bind(lTryStr)
	t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 3", a))
	b.CmpMemRbxImm8(slotTag(a), tagString)
	t.mark("jne type_error")
	b.Jne(stub)
	t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 3", bb))
	b.CmpMemRbxImm8(slotTag(bb), tagString)
	t.mark("jne type_error")
	b.Jne(stub)
	t.argSlot(0, slotPay(a), "左字符串下标")
	t.argSlot(1, slotPay(bb), "右字符串下标")
	t.helperExit(in, helperConcat)
	t.mark(fmt.Sprintf("mov qword [slot%d.tag], 3", a))
	b.MovMemRbxImm32(slotTag(a), tagString)
	t.loadRes(a, false)
	b.Bind(lDone)
}

func (t *translator) emitCompare(in *instr, d int) {
	b := t.buf
	a, bb := d-2, d-1
	stub := t.binaryStub(in, a, bb)
	lTryStr := b.Label()
	lDone := b.Label()
	t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 2", a))
	b.CmpMemRbxImm8(slotTag(a), tagNumber)
	t.mark("jne try_string")
	b.Jne(lTryStr)
	t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 2", bb))
	b.CmpMemRbxImm8(slotTag(bb), tagNumber)
	t.mark("jne type_error")
	b.Jne(stub)
	t.mark(fmt.Sprintf("movsd xmm0, [slot%d.pay]", a))
	b.MovsdXmm0MemRbx(slotPay(a))
	t.mark(fmt.Sprintf("ucomisd xmm0, [slot%d.pay]", bb))
	b.UcomisdXmm0MemRbx(slotPay(bb))
	// NaN 参与时 ucomisd 置 ZF=PF=CF=1：>、>= 用 seta/setae 天然为假，
	// <、<= 必须再与 setnp（PF=0）相与，否则 NaN < x 会误判为真。
	switch in.op {
	case vm.OpGreater:
		t.mark("seta al")
		b.SetaAl()
	case vm.OpGreaterEqual:
		t.mark("setae al")
		b.SetaeAl()
	case vm.OpLess:
		t.mark("setb al")
		b.SetbAl()
		t.mark("setnp ah  ; 排除 NaN 无序")
		b.SetnpAh()
		t.mark("and al, ah")
		b.AndAlAh()
	case vm.OpLessEqual:
		t.mark("setbe al")
		b.SetbeAl()
		t.mark("setnp ah  ; 排除 NaN 无序")
		b.SetnpAh()
		t.mark("and al, ah")
		b.AndAlAh()
	}
	t.mark("movzx rax, al")
	b.MovzxRaxAl()
	t.mark(fmt.Sprintf("mov qword [slot%d.tag], 1", a))
	b.MovMemRbxImm32(slotTag(a), tagBool)
	t.mark(fmt.Sprintf("mov [slot%d.pay], rax", a))
	b.MovMemRbxRax(slotPay(a))
	t.mark("jmp cmp_done")
	b.Jmp(lDone)
	b.Bind(lTryStr)
	t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 3", a))
	b.CmpMemRbxImm8(slotTag(a), tagString)
	t.mark("jne type_error")
	b.Jne(stub)
	t.mark(fmt.Sprintf("cmp qword [slot%d.tag], 3", bb))
	b.CmpMemRbxImm8(slotTag(bb), tagString)
	t.mark("jne type_error")
	b.Jne(stub)
	t.argImm(0, int32(byte(in.op)), "比较运算符")
	t.argSlot(1, slotPay(a), "左字符串下标")
	t.argSlot(2, slotPay(bb), "右字符串下标")
	t.helperExit(in, helperStrCompare)
	t.mark(fmt.Sprintf("mov qword [slot%d.tag], 1", a))
	b.MovMemRbxImm32(slotTag(a), tagBool)
	t.loadRes(a, false)
	b.Bind(lDone)
}

func (t *translator) emitEqual(in *instr, d int) {
	b := t.buf
	a, bb := d-2, d-1
	lFalse := b.Label()
	lBool := b.Label()
	lNum := b.Label()
	lStr := b.Label()
	lStoreTag := b.Label()
	t.mark(fmt.Sprintf("mov rax, [slot%d.tag]", a))
	b.MovRaxMemRbx(slotTag(a))
	t.mark(fmt.Sprintf("cmp rax, [slot%d.tag]", bb))
	b.CmpRaxMemRbx(slotTag(bb))
	t.mark("jne eq_false  ; 跨类型恒不等，不报错")
	b.Jne(lFalse)
	t.mark("cmp rax, 2")
	b.CmpRaxImm8(tagNumber)
	t.mark("je eq_number")
	b.Je(lNum)
	t.mark("cmp rax, 3")
	b.CmpRaxImm8(tagString)
	t.mark("je eq_string")
	b.Je(lStr)
	t.mark("cmp rax, 1")
	b.CmpRaxImm8(tagBool)
	t.mark("je eq_bool")
	b.Je(lBool)
	// 函数按身份比较（VM 的对象相等）：payload 是闭包表下标，
	// 同一下标即同一闭包对象，与 bool 一样比 payload。
	t.mark("cmp rax, 4")
	b.CmpRaxImm8(tagFunction)
	t.mark("je eq_bool  ; 函数比闭包下标（身份）")
	b.Je(lBool)
	// nil == nil
	t.mark(fmt.Sprintf("mov qword [slot%d.pay], 1  ; nil == nil", a))
	b.MovMemRbxImm32(slotPay(a), 1)
	t.mark("jmp eq_store_tag")
	b.Jmp(lStoreTag)
	b.Bind(lFalse)
	t.mark(fmt.Sprintf("mov qword [slot%d.pay], 0", a))
	b.MovMemRbxImm32(slotPay(a), 0)
	t.mark("jmp eq_store_tag")
	b.Jmp(lStoreTag)
	b.Bind(lBool)
	t.mark(fmt.Sprintf("mov rax, [slot%d.pay]", a))
	b.MovRaxMemRbx(slotPay(a))
	t.mark(fmt.Sprintf("cmp rax, [slot%d.pay]", bb))
	b.CmpRaxMemRbx(slotPay(bb))
	t.mark("sete al")
	b.SeteAl()
	t.mark("movzx rax, al")
	b.MovzxRaxAl()
	t.mark(fmt.Sprintf("mov [slot%d.pay], rax", a))
	b.MovMemRbxRax(slotPay(a))
	t.mark("jmp eq_store_tag")
	b.Jmp(lStoreTag)
	b.Bind(lNum)
	t.mark(fmt.Sprintf("movsd xmm0, [slot%d.pay]", a))
	b.MovsdXmm0MemRbx(slotPay(a))
	t.mark(fmt.Sprintf("ucomisd xmm0, [slot%d.pay]", bb))
	b.UcomisdXmm0MemRbx(slotPay(bb))
	t.mark("sete al")
	b.SeteAl()
	t.mark("setnp ah  ; NaN != NaN")
	b.SetnpAh()
	t.mark("and al, ah")
	b.AndAlAh()
	t.mark("movzx rax, al")
	b.MovzxRaxAl()
	t.mark(fmt.Sprintf("mov [slot%d.pay], rax", a))
	b.MovMemRbxRax(slotPay(a))
	t.mark("jmp eq_store_tag")
	b.Jmp(lStoreTag)
	b.Bind(lStr)
	t.argSlot(0, slotPay(a), "左字符串下标")
	t.argSlot(1, slotPay(bb), "右字符串下标")
	t.helperExit(in, helperStrEqual)
	t.loadRes(a, false)
	b.Bind(lStoreTag)
	t.mark(fmt.Sprintf("mov qword [slot%d.tag], 1", a))
	b.MovMemRbxImm32(slotTag(a), tagBool)
}
