# 原生代码生成（--engine=native）：spike 结论与 M1/M2/M3 落地记录

> 状态：spike 已完成（2026-12-02，分支 `feat/native-codegen-spike`），
> 路线确认可行。M1 已完成（2026-12-03，同分支）：脚本子集
> （算术、比较、控制流、字符串、全局/局部变量、print）全部翻译，
> 函数调用与闭包留给 M3。M2 已完成（2026-12-04，同分支）：
> 全局变量索引化内联 + 步数预算寄存器化，全局循环的 helper
> 退出开销消失。里程碑：M1 算术与打印（实际含控制流）
> → M2 全局变量内联与预算优化 → M3 函数调用与闭包 → M4 GC 集成
> → M5 全面 parity。

## spike 验证了什么

spike 的问题只有一个：**mmap 可执行内存 + Plan 9 汇编跳板**这条路
走不走得通，还是得退到「生成汇编文本调系统 `as`/`cc`」的备选
（备选会打破零外部依赖）。结论：**走得通，不需要备选。**

验收判据全部有自动化测试钉住（`internal/native/native_test.go`，
每条对应一个判据）：

| 判据 | 结果 |
|---|---|
| 跳进机器码、算、返回（add42） | ✅ |
| 浮点走 XMM0（minilang 的 number 即 float64） | ✅ |
| 控制流 + rel32 前/后向回填（循环求和 1..n） | ✅ |
| native 调 native（call rel32 + 嵌套 ret） | ✅ |
| 栈对齐状态可知且可控（movaps 不崩） | ✅（见下，结论在 M1 再次修正） |
| native 回调 Go 函数（汇编跳板 → Go helper） | ✅（见下，踩坑后调通） |
| 错误路径不崩溃（空代码、关闭后调用） | ✅ |

编码层（`internal/codegen`）与运行层（`internal/native`）的骨架
随 spike 一起落地：编码器支持标签 + rel32 回填，未绑定标签在
编码期报错；运行层 `Load` 用 `syscall.Mmap`（标准库，零外部依赖）
装入机器码，非 linux/amd64 平台明确返回 `ErrUnsupported`。

## spike 钉住的三个事实（M1 必须按这些写，不能按直觉）

### 1. 入口栈对齐：不保证（spike 结论已修正）

spike 实测机器码入口 RSP ≡ 0 (mod 16)，并据此定下「入口 16
对齐」的 ABI。M1 把 spike 测试改成外部测试包后，同一代码
`sub rsp,16; movaps` 直接 #GP 崩溃——入口对齐取决于 Go 调用链
的帧奇偶，spike 的二进制量到 ≡ 0、M1 的二进制量到 ≡ 8，
两种都真实发生过。Go 只保证 SP 8 对齐，16 对齐是调用链的
偶然属性，不是契约。

修正后的结论：**生成代码不得假设入口对齐**。M1 的生成代码
不用对齐 SSE（movsd/movq/ucomisd 都不要求对齐），帧调整用
16 的倍数只是保持现状；将来需要对齐时显式建立（保存 rsp →
sub 16 → and -16 → 用完恢复，`TestNativeStackAlignment`
验证的就是这条序列）。

### 2. 回调 Go 函数必须走 ABI0 栈参数协议

汇编里 `CALL ·someGoFunc(SB)` 调的是 ABI0 包装器：参数在
`0(SP)`、结果在 `8(SP)`，不是寄存器。跳板必须留参数帧
（`$16-0`：先把 XMM0 落到 `0(SP)`，CALL 后从 `8(SP)` 取回）。
第一版用 $0 帧直接 CALL，包装器把结果写进了它以为的参数区——
正好压在生成代码的返回地址槽上，RET 跳进野地址。这是 spike
里最隐蔽的一个坑，`callback_amd64.s` 的注释里留了完整记录。

附带事实：`reflect.Value.Pointer()` 对函数返回的就是代码入口
（已用 `runtime.FuncForPC` 核对），不要再解引用——解引用读到
的是指令字节。reflect 取到的是 ABIInternal 包装器，它转调
ABI0 跳板并在返回后重载 R14（g），所以生成代码回调后 g 仍
有效，但其余 caller-saved 寄存器必须假设全被踩掉。

### 3. 跳板是 NOSPLIT 的，M1 的真 helper 不能沿用这个假设

spike 的回调目标是叶子函数。M1 的 print 要写 `io.Writer`、
M4 的分配要走 GC——这些 Go 函数可能触发栈增长，而生成代码
运行在 goroutine 栈上、跳板是 NOSPLIT。M1 设计时必须决定
helper 调用的栈策略（见下「M1 待决」第 2 条）。

## M1 设计输入（基于现有代码结构）

翻译对象是 `vm.Chunk`（`internal/vm/chunk.go`）：单字节 opcode
+ 常量池 + 逐字节位置表。M1 只翻子集：`OpConstant`（仅 number）、
`OpAdd/OpSubtract/OpMultiply/OpDivide/OpModulo`、`OpNegate`、
`OpPrint`、`OpPop`、`OpReturn`，以及迭代 fib 需要的
`OpJump/OpJumpIfFalse/OpLoop` 与比较——严格说比较属于 M2，
M1 的 fib(20) 验收若用 while 就需要它，届时把
`OpLess/OpGreater` 等比较提前到 M1 也无妨（编码器已有 Jg）。

已定的设计决策（spike 结论直接推出的）：

- **栈式翻译**：VM 操作数栈的每个槽在 native 帧里对应一个
  16 字节槽（tag u64 + payload u64）。不用 VM 的 `Value`
  24 字节布局（kind + float64 + interface 16 字节）——interface
  的类型字在 native 侧没有意义；payload 对 number 存 float64
  位模式，对 object 存 `unsafe.Pointer`（M3/M4 才用得上，
  M1 只有 number 与 print 的字符串常量经 helper 处理）。
- **算术走 XMM**：两个操作数从槽里取到 XMM0/XMM1，
  `addsd/subsd/mulsd/divsd` 后写回。`OpModulo` 没有单指令，
  M1 用 helper 回调 `math.Mod`（回调机制已验证），不手写
  fmod 序列。语义必须与 `semantics.Arithmetic` 一致——包括
  除零行为，M1 动手前先读 `internal/semantics` 的对应实现，
  差分测试会兜底。
- **执行预算**：VM 有 `MaxExecSteps`（100M）防无限循环，native
  必须等价：帧里放一个步数计数器（Go 侧传入指针），循环
  回边（OpLoop）处递减并检查，耗尽时走错误返回路径。错误
  返回的约定：native 函数统一返回状态码（RAX）+ 结果，
  错误细节（位置、消息）经一块 Go 侧的错误缓冲回传，位置
  用 Chunk.Positions 查——错误信息与 VM 逐字一致是 parity
  的一部分。
- **print 走 helper 回调**：生成代码把槽里的 tag+payload
  交给 Go helper，helper 用现有 `vm.Format` 渲染后写出。
  这样 print 输出与 VM 逐字节一致是结构保证，不靠两边
  各写一份格式化逻辑。
- **--dump-asm**：编码器生成时同步记录每条指令的助记符注释，
  M1 在 `codegen.Buffer` 上加注释通道即可，不需要反汇编器。

M1 待决的落地结果（2026-12-03）：

1. 字符串按下标：采用，且推广到全部字符串值——Go 侧维护
   字符串表（`codegen.Runner`），常量字符串翻译时登记下标，
   拼接结果由 helper 追加登记。原生帧里只有 tag+下标，
   没有对象指针。
2. helper 栈策略：选「退出到 Go 再重入」，没选普通帧。
   生成代码从不直接 call Go：需要 helper 时把参数写进 ctx、
   以状态码退出，Go 驱动层执行后按 resume 号重入。这样
   Go 帧永远不在生成代码下方，栈增长不会穿过未知 PC；
   且每个 helper 出口都是现成的 GC 根扫描点（M4 直接复用，
   不必再引入 PushRoot/PopRoot 的调用点纪律）。代价是每次
   helper 都要走一遍退出/重入：实测全局变量循环只比 VM
   快约 1.2×（每轮多次退出），而纯局部变量循环约 9.8×。
   M2 把全局变量改成索引化数组内联后，这项差距应基本消失。
3. mprotect 去写权限：仍推迟 M5（不变）。

另外两条与设计输入不同的落地选择：

- 步数预算改为**逐指令扣减**（设计输入写的是循环回边扣减）：
  每条字节码入口 `dec` 一次，与 VM 的逐指令计数 1:1 对齐，
  「执行步数超过 N 步」的错误位置与 VM 逐字一致（实测同一
  程序两引擎报同一行同一列）。代价是每条指令多 2 条机器
  指令；M2 评估改回回边扣减时需同步放宽位置一致性。
- 控制流与比较直接进了 M1（设计输入允许提前）：M1 实际
  翻译了全部脚本子集指令，只剩 OpCall/OpClosure/
  OpCloseUpvalue/OpGetUpvalue/OpSetUpvalue 报「暂不支持」
  的编译阶段诊断。M2 因此改为全局变量内联与预算优化。

## M1 验收结果（2026-12-03）

- `examples/01-basics.ml` 在 `--engine=native` 下输出与 VM
  逐字节一致；迭代 fib(20) 输出 6765。
- `--dump-asm` 打印带字节与注释的汇编（编码期 Mark 通道）。
- 差分：300 个无函数随机程序（`programNoFn`）native 与 VM
  输出逐字节一致、运行时错误文案逐字一致；手写用例另覆盖
  除零/NaN/2^53/短路/遮蔽/预算耗尽。
- 性能数据点（本机共享 VM，单次粗测）：500 万次局部变量
  累加循环 VM 0.802s / native 0.082s（约 9.8×）；100 万次
  全局变量循环 VM 0.270s / native 0.228s（helper 退出主导，
  M2 内联全局后重测）。
- REPL 支持 `:engine native`；`bench --engine=native` 明确
  报错（递归 fib 需 M3 的函数调用）。

## M2 落地记录（2026-12-04）

M2 做两件事，都只动 `internal/codegen`，不改字节码与 VM：

**全局变量索引化内联。** Runner 给每个全局名分配只增不减的
下标（与字符串表同一套路，会话内稳定），全局值存 `gvals`
数组（每全局 tag+payload 两字），定义状态存 `gdef` 数组
（每全局一字）。ctx 新增两个指针字段，生成代码按下标直读
直写：Define 写值并置 defined；Get/Set 先查 defined，为 0
跳错误桩，文案与位置与 VM 逐字一致（`未定义的变量 'x'` /
`不能给未定义的变量 'x' 赋值…`）。翻译期分配下标不等于定义
——从未定义过的名字读它仍报未定义。三个全局 helper 就此
退役，helper 只剩 print、取模、字符串拼接/比较/相等。
指针以 uint64 存进 ctx 的安全性：数组经 Runner 在 Run 期间
可达且 Go GC 不移动对象；生成代码只在引用全局的 Chunk 里
解引用，而引用即已在 Compile 时分配下标，数组必非空。
报错前已定义的全局保留（与 VM 的 map 边写边执行一致），
有专门测试钉住，防止将来改拷贝进出时回滚。

**步数预算寄存器化。** 预算计数器从 ctx 内存搬进 r12：
入口装入，helper/错误退出前存回，逐指令 `dec r12`。计数
语义与逐指令位置对齐完全不变（预算错误仍与 VM 同行同列），
只是每条指令少一次内存读改写。M1 时评估的「改回边扣减」
方案不需要了——寄存器化拿到了大部分收益且不放宽一致性。

**实测（本机共享 VM，端到端含进程启动，各 3 次取中位）：**

| 程序 | VM | M1 native | M2 native |
|---|---|---|---|
| 全局变量循环 100 万次 | 279ms | 217ms（约 1.3×） | **18ms（约 15×）** |
| 局部变量循环 500 万次 | 792ms | 85ms（约 9.3×） | **61ms（约 13×）** |

全局循环 M2 比 M1 快约 12×，与局部循环同量级（Go 基准：
全局 11.5ms/op、局部 11.3ms/op，每 op 100 万次迭代）——
M1 记录里「内联后差距应基本消失」的预期兑现。局部循环的
85→61ms 来自预算寄存器化。

验收：13 个包全绿（含 300 程序 native/VM 差分）；新增测试
覆盖全局内联的 dump 形态、M2 指令编码字节、未定义读写
文案、报错后全局保留、跨 Chunk 持久化；`BenchmarkNative
GlobalLoop/LocalLoop` 留作回归参照。

## M3 落地记录（2026-12-05）

M3 做函数调用与闭包，只动 `internal/codegen` 与 cmd 的
bench/session 入口，不改字节码与 VM：

**调用经驱动层递归执行。** 脚本与每个函数各自翻译成一个
Program（函数入口深度 1+arity，槽 0 是被调闭包、参数由
驱动层填入，与 VM 帧布局一致）。`OP_CALL` 以 helper 退出
到驱动层，驱动层校验被调者与参数个数后递归执行被调帧
（`runFrame`），返回值写回被调者槽。生成代码仍不直接
call Go，spike 定的安全边界不变。帧的 ctx+槽位缓冲与帧
对象都经池复用且不清空（槽位只在写后读，与 VM 的栈数组
同理）——池化前递归 fib 比 VM 慢（每次调用两次 Go 分配），
池化后反超（见下表）。

**闭包与 upvalue。** 值表示新增 tag 4（函数），payload 是
Runner 闭包表下标（与字符串表同一套路，只增不减）。upvalue
是 Go 侧 cell：open 时别名到所属帧的槽位（同槽捕获复用
同一个 cell，与 VM 的 `captureUpvalue` 一致），帧返回或
`OP_CLOSE_UPVALUE` 时关闭（拷值脱钩）。`OP_CLOSURE` 与
upvalue 读写都是 helper 出口。函数按身份比较（闭包表下标
相等即同一对象）；`print` 渲染 `<fn 名字>` / `<native fn
名字>`，与 VM 共用 `semantics.FormatFunc`。内置函数 clock
在 `NewRunner` 时登记为闭包表 0 号并定义为全局（与 VM 的
`NewVM` 一致），返回 Unix 毫秒，与 VM 同义。

**三处上限与 VM 逐项对齐。** 步数预算跨帧共享一个计数器
（ctx.budget 在帧间传递、被调帧返回时存回），逐指令位置
不变——预算在被调帧内耗尽时错误落在被调函数里，与 VM
一致。调用深度按 VM 的 frameCount 计数（脚本帧为 1，上限
`FramesMax`），报错文案与位置（调用点）一致。操作数栈
上限：每条 push 指令前检查 `基址 >= StackMax - 深度`，
基址按 VM 的 slotBase 公式算出并写入 ctx.stackbase；宽帧
（40 个局部）无限递归先撞栈上限、窄帧先撞深度上限，两种
报错的位置与文案都有专门测试与 VM 逐字对比。

**实测（本机共享 VM，`minilang bench` 内部中位数再取 3 次
中位；Go 基准为 fib(25) 每 op）：**

| 程序 | tree | VM | native |
|---|---|---|---|
| 递归 fib(30)（约 269 万次调用） | 2467ms | 408ms | **235ms（约 1.7× VM、10.5× tree）** |
| Go 基准 fib(25) | — | 35.8ms/op | **22.8ms/op（约 1.6×）** |
| 全局/局部循环 100 万次（M2 回归） | — | — | 11.6 / 11.1 ms/op（与 M2 同量级） |

调用开销仍在（每次调用一次 helper 退出 + 一次 Go 递归 +
一次跳板进入，合计约 87ns/调用），但函数体指令的原生
执行已经盖过它。native 到 native 的直连调用（帧栈进 ctx
内存、闭包/upvalue 全部内联）是 M4 的事，预期把递归
场景的倍率再拉开；M4 同时处理 GC 根（helper 出口即根
扫描点，见下）。

验收：13 个包全绿（含 `-race`）；native 差分切换到含
函数的 `program()` 生成器，300 个程序全部对比、跳过 0
（递归 fib 模板、闭包工厂、短路探针）；手写用例覆盖互
递归、局部函数递归、三级嵌套闭包、循环内捕获（块内变量
逐轮独立、循环变量共享）、函数相等与打印、clock、参数
个数/调用非函数/深度溢出/栈溢出/被调帧预算五类错误
文案；示例 03/04/06 与 VM 逐字节一致；REPL 跨行定义
函数与闭包计数器有专门测试（被闭包引用的子 Program 不随
单行 Close 释放）；`bench --engine=native` 已启用。

已知限制：闭包表与帧缓冲池只增不减（会话级，与字符串表
同理）；upvalue 读写每次 helper 退出（计数器类闭包的热
循环不如全局内联快，M4 内联时一并处理）。

## 与既有工作的关系

- 本分支基于 main `cc3eb5f`。spike 部分与 Gap-3 的 12 个
  修复分支互不重叠；M1 另触及 `cmd/minilang`（flags/session/
  repl/bench）与 `test/differential_gen.go`，与 Gap-3 的 CLI
  相关 P2 分支可能有文本冲突，推送前做一次合并模拟确认
  顺序（见 gap3-push-checklist.md）。
- 差分测试基建已复用：M1/M2 用 `programNoFn` 生成无函数
  程序做 native/VM 双路比对；M3 起切换到含函数的 `program`
  做三路比对（`programNoFn` 保留作无函数子集的隔离回归
  入口）。
- GC 根追踪：helper 出口即根扫描点（见上待决 2），M4 在
  驱动层处理 helper 时扫描值槽区即可，不需要新机制。
