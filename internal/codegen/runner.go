// runner.go 是原生运行驱动层（M1 2026-12-03，M3 扩充）：
// 持有字符串表、全局变量表与闭包表，负责把翻译好的机器码装入
// 可执行内存、驱动「进入 → helper 退出 → 重入」循环，并把原生
// 错误格式化成与 VM 逐字一致的诊断（同一套文案、同一源码位置）。
//
// Runner 跨 Chunk 存活（REPL 每行一个 Chunk）：字符串表只增不减，
// 下标在会话内稳定；全局变量表与闭包表同理。一次性运行（run 文件）
// 用一个新 Runner 跑一个 Chunk 即可。
//
// 函数调用（M3）：每个函数 Chunk 各自翻译成一个 Program。OP_CALL
// 以 helper 退出到驱动层，驱动层校验被调者后递归执行被调帧
// （runFrame），参数与返回值经帧槽位拷贝——帧布局与 VM 一致
// （槽 0 是被调闭包、参数在其后）。步数预算在帧间经 ctx.budget
// 传递、由 runState 持有，跨帧计数与 VM 的单趟计数逐指令对齐；
// 调用深度按 VM 的 frameCount 语义计数（脚本帧算第 1 层，
// 上限 FramesMax）；每帧的 VM 栈基址按 VM 的 slotBase 公式算出，
// push 类指令的栈上限检查据此报错（见 translate.go stackCheck）。
//
// 闭包与 upvalue：闭包表只增不减，payload 是表下标。upvalue 是
// Go 侧的 cell：open 状态别名到所属帧的槽位（读写直达槽位，
// 与 VM 的 open upvalue 同义），帧返回或 OP_CLOSE_UPVALUE 时
// 关闭（把槽位值拷进 cell 并脱钩）。帧的槽位缓冲经 Runner 的
// 池复用且不清空——与 VM 的栈数组一样，槽位只在写后读，
// 编译器保证读必在写之后。
package codegen

import (
	"fmt"
	"io"
	"math"
	"time"
	"unsafe"

	"github.com/OL486/minilang/internal/diag"
	"github.com/OL486/minilang/internal/native"
	"github.com/OL486/minilang/internal/semantics"
	"github.com/OL486/minilang/internal/vm"
)

// nvalue 是 Go 侧的值表示，与值槽的 (tag, payload) 一一对应。
type nvalue struct {
	tag uint64
	pay uint64
}

// Result 是 Chunk 执行的返回值（脚本的隐式 return 值）。
type Result struct {
	Tag uint64
	Pay uint64
	Str string // Tag == tagString 时的字符串内容
	Fn  string // Tag == tagFunction 时的函数渲染（如 <fn fib>）
}

// closureRec 是闭包表里的一条记录：一个运行期函数值。
type closureRec struct {
	fn     *vm.ObjFunction // nil 表示内置函数或脚本闭包
	prog   *Program        // fn 的已翻译程序（内置函数为 nil）
	upvals []*cell
	native string // 内置函数名（"" 表示普通闭包）
}

// displayName 与 VM 的 displayName 一致：空名（脚本）渲染为 script。
func (c *closureRec) displayName() string {
	if c.native != "" {
		return c.native
	}
	if c.fn == nil || c.fn.Name == "" {
		return "script"
	}
	return c.fn.Name
}

func (c *closureRec) arity() int {
	if c.native != "" {
		return 0 // 目前唯一的内置函数 clock 是 0 参
	}
	return c.fn.Arity
}

// cell 是 upvalue 的存储：open 时别名到帧的槽位，关闭后持有副本。
type cell struct {
	frame  *frame
	slot   int
	closed bool
	val    nvalue
}

func (c *cell) get() nvalue {
	if c.closed {
		return c.val
	}
	return c.frame.slot(c.slot)
}

func (c *cell) set(v nvalue) {
	if c.closed {
		c.val = v
		return
	}
	c.frame.setSlot(c.slot, v)
}

// frame 是一次 Program 执行的帧状态（脚本帧或被调帧）。
type frame struct {
	prog    *Program
	chunk   *vm.Chunk
	buf     []uint64 // ctx 头 + 值槽区
	closure *closureRec
	base    int // 本帧在 VM 栈模型中的槽基址（slotBase）
	open    map[int]*cell
}

func (f *frame) word(off int) uint64       { return f.buf[off/8] }
func (f *frame) setWord(off int, v uint64) { f.buf[off/8] = v }
func (f *frame) slot(i int) nvalue {
	return nvalue{tag: f.buf[ctxHeader/8+i*2], pay: f.buf[ctxHeader/8+i*2+1]}
}
func (f *frame) setSlot(i int, v nvalue) {
	f.buf[ctxHeader/8+i*2] = v.tag
	f.buf[ctxHeader/8+i*2+1] = v.pay
}

// capture 返回本帧槽位 slot 的 open cell（同槽复用，与 VM 的
// captureUpvalue 一致：同一变量被两个闭包捕获时共享一个 cell）。
// open map 懒分配：绝大多数帧从不捕获，省一次每调用分配。
func (f *frame) capture(slot int) *cell {
	if c, ok := f.open[slot]; ok {
		return c
	}
	if f.open == nil {
		f.open = make(map[int]*cell)
	}
	c := &cell{frame: f, slot: slot}
	f.open[slot] = c
	return c
}

// closeFrom 关闭槽位 >= min 的全部 open cell（OP_CLOSE_UPVALUE
// 的 min 是栈顶槽，帧返回时 min=0，与 VM 的 closeUpvalues 一致）。
func (f *frame) closeFrom(min int) {
	for s, c := range f.open {
		if s >= min {
			c.val = f.slot(s)
			c.closed = true
			delete(f.open, s)
		}
	}
}

// runState 是一次顶层 Run 的共享状态：预算与调用深度跨帧传递。
type runState struct {
	budget int64
	depth  int // 当前帧数（脚本帧为 1，与 VM 的 frameCount 一致）
}

// Runner 是原生引擎的会话状态。
type Runner struct {
	out     io.Writer
	strings []string
	strIdx  map[string]int

	// 全局变量的索引化存储（M2）：名字 → 下标只增不减，gvals 每
	// 全局两字（tag、payload），gdef 每全局一字（0 未定义、1 已
	// 定义）。生成代码经 ctx 里的两个指针直读直写这两块数组，
	// 不再为每次全局访问退出到 Go。
	gIdx  map[string]int
	gvals []uint64
	gdef  []uint64

	// 闭包表（M3）：只增不减，函数值的 payload 是表下标。
	// 下标 0 是内置函数 clock（NewRunner 时登记并定义为全局，
	// 与 VM 的 NewVM 一致）。
	closures []*closureRec

	// 函数对象 → 已翻译子程序（M3）：Compile 时登记全部嵌套
	// 函数，OP_CLOSURE 据此找到被闭包化函数的 Program。
	fnProgs map[*vm.ObjFunction]*Program

	// 帧缓冲池：被调帧的 ctx+槽位缓冲复用，避免每次调用分配。
	bufs [][]uint64
	// 帧对象池：帧返回时 open cell 已全部关闭（closed cell 不再
	// 解引用 frame），帧对象可安全复用。
	frames []*frame
}

// NewRunner 创建一个原生引擎会话。out 是 print 的输出目标。
func NewRunner(out io.Writer) *Runner {
	r := &Runner{
		out:     out,
		strIdx:  make(map[string]int),
		gIdx:    make(map[string]int),
		fnProgs: make(map[*vm.ObjFunction]*Program),
	}
	r.closures = append(r.closures, &closureRec{native: "clock"})
	ci := r.globalIndex("clock")
	r.gvals[ci*2] = tagFunction
	r.gvals[ci*2+1] = 0
	r.gdef[ci] = 1
	return r
}

// globalIndex 给全局名分配下标（同名同下标，只增不减）。
// 分配不等于定义：新下标的 gdef 为 0，读/写它仍报未定义，
// 与 VM 的 map 未命中行为一致。
func (r *Runner) globalIndex(name string) int {
	if i, ok := r.gIdx[name]; ok {
		return i
	}
	i := len(r.gdef)
	r.gIdx[name] = i
	r.gvals = append(r.gvals, 0, 0)
	r.gdef = append(r.gdef, 0)
	return i
}

// intern 把字符串登记进字符串表并返回下标（同串同下标）。
func (r *Runner) intern(s string) int {
	if i, ok := r.strIdx[s]; ok {
		return i
	}
	i := len(r.strings)
	r.strings = append(r.strings, s)
	r.strIdx[s] = i
	return i
}

// getBuf 从池里取一块至少 words 字的帧缓冲（不清空，理由见文件头）。
func (r *Runner) getBuf(words int) []uint64 {
	for i, b := range r.bufs {
		if cap(b) >= words {
			r.bufs = append(r.bufs[:i], r.bufs[i+1:]...)
			return b[:words]
		}
	}
	return make([]uint64, words)
}

func (r *Runner) putBuf(b []uint64) {
	if len(r.bufs) < 128 {
		r.bufs = append(r.bufs, b)
	}
}

func (r *Runner) getFrame() *frame {
	if n := len(r.frames); n > 0 {
		f := r.frames[n-1]
		r.frames = r.frames[:n-1]
		return f
	}
	return &frame{}
}

func (r *Runner) putFrame(f *frame) {
	f.prog = nil
	f.chunk = nil
	f.buf = nil
	f.closure = nil
	f.open = nil
	if len(r.frames) < 128 {
		r.frames = append(r.frames, f)
	}
}

// Compile 翻译脚本 Chunk 并装入可执行内存；Chunk 树里全部函数
// 的 Chunk 一并翻译（M3），子 Program 登记在 Runner.fnProgs 并
// 挂在返回值 Program 的 subs 上（Close 时按 refs 释放）。
// 平台不支持时返回 native.ErrUnsupported（调用方据此提示改用
// VM 引擎）。用完须调用 Program.Close 释放内存。
func (r *Runner) Compile(chunk *vm.Chunk) (*Program, error) {
	prog, err := r.compileChunk(chunk, 1, 0)
	if err != nil {
		return nil, err
	}
	seen := map[*vm.ObjFunction]bool{}
	var walk func(c *vm.Chunk) error
	walk = func(c *vm.Chunk) error {
		for _, v := range c.Constants {
			fn, ok := v.AsObject().(*vm.ObjFunction)
			if !ok || seen[fn] {
				continue
			}
			seen[fn] = true
			sub, err := r.compileChunk(fn.Chunk, 1+fn.Arity, fn.UpvalueCount)
			if err != nil {
				return err
			}
			r.fnProgs[fn] = sub
			prog.subs = append(prog.subs, sub)
			if err := walk(fn.Chunk); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(chunk); err != nil {
		prog.Close()
		return nil, err
	}
	return prog, nil
}

func (r *Runner) compileChunk(chunk *vm.Chunk, entryDepth, upvalueCount int) (*Program, error) {
	prog, err := translateChunk(chunk, r.intern, r.globalIndex, entryDepth, upvalueCount)
	if err != nil {
		return nil, err
	}
	fn, err := native.Load(prog.code)
	if err != nil {
		return nil, err
	}
	prog.runner = r
	prog.fn = fn
	return prog, nil
}

// RunChunk 编译并执行一个 Chunk（一次性路径，自动释放内存）。
func (r *Runner) RunChunk(chunk *vm.Chunk) (Result, error) {
	prog, err := r.Compile(chunk)
	if err != nil {
		return Result{}, err
	}
	defer prog.Close()
	return prog.Run()
}

// LookupGlobal 按名查全局变量（bench 与测试用）。
func (r *Runner) LookupGlobal(name string) (Result, bool) {
	i, ok := r.gIdx[name]
	if !ok || r.gdef[i] == 0 {
		return Result{}, false
	}
	return r.resultOf(nvalue{tag: r.gvals[i*2], pay: r.gvals[i*2+1]}), true
}

func (r *Runner) resultOf(v nvalue) Result {
	res := Result{Tag: v.tag, Pay: v.pay}
	switch v.tag {
	case tagString:
		res.Str = r.strings[v.pay]
	case tagFunction:
		res.Fn = r.formatValue(v.tag, v.pay)
	}
	return res
}

// Close 释放可执行内存。可重复调用。被存活闭包引用的子 Program
// （refs > 0，如 REPL 里跨行定义的函数）不在此释放——闭包表
// 只增不减，它们随会话存活。
func (p *Program) Close() error {
	var firstErr error
	if p.fn != nil && p.refs == 0 {
		firstErr = p.fn.Close()
		p.fn = nil
	}
	for _, sub := range p.subs {
		if sub.fn != nil && sub.refs == 0 {
			if err := sub.fn.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
			sub.fn = nil
		}
	}
	return firstErr
}

// Run 执行已装入的机器码（脚本帧），驱动 helper 退出/重入与
// 被调帧递归直至完成或报错。
func (p *Program) Run() (Result, error) {
	if p.fn == nil {
		return Result{}, fmt.Errorf("codegen: Program 未装入或已关闭")
	}
	r := p.runner
	// 脚本闭包登记进闭包表：槽 0 的值与 VM 一致（脚本函数自身）。
	// 它不可被用户代码按名引用，不计 refs，Program 仍可 Close。
	script := &closureRec{prog: p}
	r.closures = append(r.closures, script)
	scriptIdx := uint64(len(r.closures) - 1)

	state := &runState{budget: int64(semantics.MaxExecSteps), depth: 1}
	fr := &frame{
		prog:    p,
		chunk:   p.chunk,
		buf:     r.getBuf(ctxHeader/8 + p.maxSlots*2),
		closure: script,
		base:    0,
	}
	fr.setSlot(0, nvalue{tag: tagFunction, pay: scriptIdx})
	res, err := r.runFrame(state, fr)
	r.putBuf(fr.buf)
	if err != nil {
		return Result{}, err
	}
	return r.resultOf(res), nil
}

// runFrame 执行一帧：进入 → helper 退出 → 重入循环。预算在每次
// 进入前从 state 写入 ctx、退出后读回 state，帧间连续计数。
func (r *Runner) runFrame(state *runState, fr *frame) (nvalue, error) {
	p := fr.prog
	fr.setWord(offResume, 0)
	fr.setWord(offStackBase, uint64(fr.base))
	// 全局数组指针以 uint64 形式放进 ctx，GC 不扫描它；安全性靠
	// 两点：数组经 Runner 在整个 Run 期间可达（不会被回收），且
	// Go 的 GC 不移动对象（地址稳定）。生成代码只在引用了全局
	// 的 Chunk 里解引用这两个指针，而引用即已在 Compile 时分配
	// 下标，所以解引用时数组必非空。
	if len(r.gvals) > 0 {
		fr.setWord(offGlobalsPtr, uint64(uintptr(unsafe.Pointer(&r.gvals[0]))))
		fr.setWord(offGlobalsDef, uint64(uintptr(unsafe.Pointer(&r.gdef[0]))))
	}
	ctx := unsafe.Pointer(&fr.buf[0])

	for {
		fr.setWord(offBudget, uint64(state.budget))
		status, err := p.fn.CallPtr(ctx)
		if err != nil {
			return nvalue{}, err
		}
		state.budget = int64(fr.word(offBudget))
		switch status {
		case statusDone:
			// 帧返回：关闭全部 open upvalue（VM 的 OpReturn
			// 调 closeUpvalues(slotBase)），再交出返回值。
			fr.closeFrom(0)
			return nvalue{tag: fr.word(offResTag), pay: fr.word(offResPay)}, nil
		case statusError:
			return nvalue{}, p.formatError(fr.word)
		case statusHelper:
			if err := r.doHelper(state, fr); err != nil {
				return nvalue{}, err
			}
		default:
			return nvalue{}, fmt.Errorf("codegen: 生成代码返回未知状态 %d", status)
		}
	}
}

// doHelper 执行一次 helper 请求。print/字符串/取模不产生运行时
// 诊断；调用类 helper（M3）按 VM 的文案与位置返回诊断。
func (r *Runner) doHelper(state *runState, fr *frame) error {
	switch fr.word(offHelperID) {
	case helperPrint:
		fmt.Fprintln(r.out, r.formatValue(fr.word(offArg0), fr.word(offArg1)))
	case helperMod:
		res := math.Mod(math.Float64frombits(fr.word(offArg0)), math.Float64frombits(fr.word(offArg1)))
		fr.setWord(offResPay, math.Float64bits(res))
	case helperConcat:
		s := r.strings[fr.word(offArg0)] + r.strings[fr.word(offArg1)]
		fr.setWord(offResPay, uint64(r.intern(s)))
	case helperStrCompare:
		a, b := r.strings[fr.word(offArg1)], r.strings[fr.word(offArg2)]
		var res bool
		switch vm.Op(fr.word(offArg0)) {
		case vm.OpGreater:
			res = a > b
		case vm.OpGreaterEqual:
			res = a >= b
		case vm.OpLess:
			res = a < b
		case vm.OpLessEqual:
			res = a <= b
		default:
			return fmt.Errorf("codegen: 字符串比较收到未知运算符 %d", fr.word(offArg0))
		}
		fr.setWord(offResPay, boolPay(res))
	case helperStrEqual:
		fr.setWord(offResPay, boolPay(r.strings[fr.word(offArg0)] == r.strings[fr.word(offArg1)]))
	case helperClosure:
		return r.doClosure(fr)
	case helperCall:
		return r.doCall(state, fr)
	case helperGetUpvalue:
		v := fr.closure.upvals[fr.word(offArg0)].get()
		fr.setWord(offResTag, v.tag)
		fr.setWord(offResPay, v.pay)
	case helperSetUpvalue:
		fr.closure.upvals[fr.word(offArg0)].set(nvalue{tag: fr.word(offArg1), pay: fr.word(offArg2)})
	case helperCloseUpvalue:
		fr.closeFrom(int(fr.word(offArg0)))
	default:
		return fmt.Errorf("codegen: 生成代码请求未知 helper %d", fr.word(offHelperID))
	}
	return nil
}

// doClosure 执行 OP_CLOSURE：按字节码偏移重读函数常量与 upvalue
// 描述，建闭包并捕获（isLocal 捕获本帧槽位，否则转发本帧闭包
// 的 upvalue，与 VM 的 OpClosure 一致）。
func (r *Runner) doClosure(fr *frame) error {
	off := int(fr.word(offArg0))
	code := fr.chunk.Code
	fn, ok := fr.chunk.Constants[int(code[off+1])].AsObject().(*vm.ObjFunction)
	if !ok {
		return fmt.Errorf("codegen: 偏移 %d 的 OP_CLOSURE 常量不是函数", off)
	}
	prog := r.fnProgs[fn]
	if prog == nil {
		return fmt.Errorf("codegen: 函数 %s 未翻译", fn.Name)
	}
	cl := &closureRec{fn: fn, prog: prog, upvals: make([]*cell, fn.UpvalueCount)}
	for i := 0; i < fn.UpvalueCount; i++ {
		isLocal := code[off+2+2*i] == 1
		index := int(code[off+3+2*i])
		if isLocal {
			cl.upvals[i] = fr.capture(index)
		} else {
			cl.upvals[i] = fr.closure.upvals[index]
		}
	}
	prog.refs++
	r.closures = append(r.closures, cl)
	fr.setWord(offResTag, tagFunction)
	fr.setWord(offResPay, uint64(len(r.closures)-1))
	return nil
}

// doCall 执行 OP_CALL：校验被调者与参数个数（文案与位置同 VM
// 的 callValue/callClosure），然后递归执行被调帧。
func (r *Runner) doCall(state *runState, fr *frame) error {
	argc := int(fr.word(offArg0))
	off := int(fr.word(offArg1))
	calleeSlot := int(fr.word(offArg2))
	depth := int(fr.word(offArg3))
	pos := fr.chunk.PosAt(off)

	callee := fr.slot(calleeSlot)
	if callee.tag != tagFunction {
		return diag.New(diag.StageRuntime, pos.Line, pos.Col,
			"%s 不是函数，不能调用", typeName(callee.tag))
	}
	cl := r.closures[callee.pay]
	if cl.native != "" {
		if argc != cl.arity() {
			return diag.New(diag.StageRuntime, pos.Line, pos.Col,
				"内置函数 %s 需要 %d 个参数，传入了 %d 个", cl.native, cl.arity(), argc)
		}
		// clock：与 VM 一致，返回当前 Unix 毫秒时间戳。
		fr.setWord(offResTag, tagNumber)
		fr.setWord(offResPay, math.Float64bits(float64(time.Now().UnixMilli())))
		return nil
	}
	if argc != cl.fn.Arity {
		return diag.New(diag.StageRuntime, pos.Line, pos.Col,
			"函数 %s 需要 %d 个参数，传入了 %d 个", cl.displayName(), cl.fn.Arity, argc)
	}
	if state.depth >= vm.FramesMax {
		return diag.New(diag.StageRuntime, pos.Line, pos.Col,
			"调用栈溢出：调用帧超过 %d 层", vm.FramesMax)
	}

	sub := r.getFrame()
	sub.prog = cl.prog
	sub.chunk = cl.prog.chunk
	sub.buf = r.getBuf(ctxHeader/8 + cl.prog.maxSlots*2)
	sub.closure = cl
	// VM 的 slotBase = sp - argc - 1，sp = 本帧基址 + 调用前深度。
	sub.base = fr.base + depth - argc - 1
	sub.setSlot(0, callee)
	for i := 0; i < argc; i++ {
		sub.setSlot(1+i, fr.slot(calleeSlot+1+i))
	}
	state.depth++
	res, err := r.runFrame(state, sub)
	state.depth--
	r.putBuf(sub.buf)
	r.putFrame(sub)
	if err != nil {
		return err
	}
	fr.setWord(offResTag, res.tag)
	fr.setWord(offResPay, res.pay)
	return nil
}

func boolPay(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

// formatValue 把值渲染成 print 的输出，与 VM 的 Format 逐字节一致：
// 原始值走 semantics.FormatPrimitive，函数走 FormatFunc。
func (r *Runner) formatValue(tag, pay uint64) string {
	if tag == tagFunction {
		cl := r.closures[pay]
		return semantics.FormatFunc(cl.displayName(), cl.native != "")
	}
	s, _ := semantics.FormatPrimitive(r.toAny(tag, pay))
	return s
}

// toAny 把 (tag, payload) 还原成 semantics 的原始值表示，
// 供 FormatPrimitive 使用（与 VM 的 Format 走同一条格式化路径）。
func (r *Runner) toAny(tag, pay uint64) any {
	switch tag {
	case tagBool:
		return pay != 0
	case tagNumber:
		return math.Float64frombits(pay)
	case tagString:
		return r.strings[pay]
	default:
		return nil
	}
}

// formatError 把原生错误码格式化成与 VM 逐字一致的诊断。
func (p *Program) formatError(word func(int) uint64) error {
	off := int(word(offErrOff))
	pos := p.chunk.PosAt(off)
	switch word(offErrCode) {
	case errBudget:
		return diag.New(diag.StageRuntime, pos.Line, pos.Col,
			"执行步数超过 %d 步（常见原因：无限循环）", semantics.MaxExecSteps)
	case errBinaryType:
		return diag.New(diag.StageRuntime, pos.Line, pos.Col,
			"运算符 %s 不支持 %s 与 %s",
			opSymbol(vm.Op(word(offErrOp))), typeName(word(offErrTagA)), typeName(word(offErrTagB)))
	case errNegateType:
		return diag.New(diag.StageRuntime, pos.Line, pos.Col,
			"一元 - 只能作用于 number，实际是 %s", typeName(word(offErrTagA)))
	case errUndefinedGet:
		return diag.New(diag.StageRuntime, pos.Line, pos.Col,
			"未定义的变量 '%s'", p.runner.strings[word(offErrName)])
	case errUndefinedSet:
		return diag.New(diag.StageRuntime, pos.Line, pos.Col,
			"不能给未定义的变量 '%s' 赋值（minilang 没有隐式全局变量）",
			p.runner.strings[word(offErrName)])
	case errStackOverflow:
		return diag.New(diag.StageRuntime, pos.Line, pos.Col,
			"VM 栈溢出：操作数栈超过 %d 个槽位（常见原因：无限递归、或表达式嵌套过深）", vm.StackMax)
	default:
		return fmt.Errorf("codegen: 生成代码内部错误（错误码 %d，字节码偏移 %d）", word(offErrCode), off)
	}
}

func typeName(tag uint64) string {
	switch tag {
	case tagBool:
		return "bool"
	case tagNumber:
		return "number"
	case tagString:
		return "string"
	case tagFunction:
		return "function"
	default:
		return "nil"
	}
}

// opSymbol 与 VM 错误信息里的运算符文本一致（token.OpText 的对应项）。
func opSymbol(op vm.Op) string {
	switch op {
	case vm.OpAdd:
		return "+"
	case vm.OpSubtract:
		return "-"
	case vm.OpMultiply:
		return "*"
	case vm.OpDivide:
		return "/"
	case vm.OpModulo:
		return "%"
	case vm.OpGreater:
		return ">"
	case vm.OpGreaterEqual:
		return ">="
	case vm.OpLess:
		return "<"
	case vm.OpLessEqual:
		return "<="
	default:
		return op.String()
	}
}
