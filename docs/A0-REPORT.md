# TASK-A0 执行报告（地基修复）

执行环境（实测）：Windows 10，`go version go1.27.1 windows/amd64`（任务书写的是 1.25.5，本机实际是 1.27.1；`go.mod` 的 go 指令为 `go 1.25.5`），
模块名 `gobot`，工作目录 `E:\Canmao`。所有构建/测试命令均带 `GOPROXY=https://goproxy.cn,direct`。

## 做了什么

1. **修 examples 让 `go build ./...` 通过**：给 `examples/echo/main.go`、`examples/groupadmin/main.go` 各加
   `//go:build ignore` 构建标签 + 一段说明注释（为什么不写 `func main`），**没有**补 `func main()`。理由见下节。
2. **`onebot/` 只调研不删**：读了三个文件，量了行数，写入本报告「onebot 调研」，文件仍在工作树、未删除、未提交，等确认。
3. **新增最小 CI** `.github/workflows/ci.yml`：ubuntu-latest 上依次跑 `go build ./...`、`go vet ./...`、`go test ./...`，
   Go 版本取 `go.mod` 的 go 指令，三个 step 都设 `GOPROXY=https://goproxy.cn,direct`。
4. **把 SDK 迁移落成 2 个本地 commit**（未 push、未 rebase/amend 任何已有提交）：
   - `77caa5b` `refactor(qq): 接入官方 SDK botgo，移除 OneBot/自研转发`（147 files changed, 10672 insertions(+), 25951 deletions(-)）
   - `4e281da` `ci: 增加最小构建与测试流水线`（3 files changed, 101 insertions(+), 233 deletions(-)）
5. `.gitignore` **未改动**：第 18 行本来就有 `.local.*`，`config.yaml` 也已被第 10 行忽略（证据见「排除清单」），无需补行。
6. 本报告 `docs/A0-REPORT.md`（UTF-8 无 BOM）。

**未做**：`onebot/` 未删未提交；没有修 `services/web` 的测试失败（原因见「未完成 / 卡住」）；没有 push。

## 验收命令输出

以下为本机实测原文（`cmd /v:on` 下运行，`exit=` 取自 `!ERRORLEVEL!`）。

```
$ go build ./...
exit=0
(无输出)
```

```
$ go vet ./...
exit=0
(无输出)
```

```
$ go test ./...
exit=1
?   	gobot	[no test files]
ok  	gobot/adapter	(cached)
ok  	gobot/core	(cached)
?   	gobot/onebot	[no test files]
?   	gobot/pluginapi	[no test files]
ok  	gobot/services/acp	(cached)
ok  	gobot/services/ai	(cached)
ok  	gobot/services/community	(cached)
?   	gobot/services/dashscope	[no test files]
ok  	gobot/services/file	(cached)
ok  	gobot/services/groupreq	(cached)
?   	gobot/services/mcp	[no test files]
ok  	gobot/services/memory	(cached)
ok  	gobot/services/plugin	(cached)
ok  	gobot/services/sched	(cached)
ok  	gobot/services/shell	(cached)
?   	gobot/services/skill	[no test files]
--- FAIL: TestWorkerErrorAndCancellation (0.16s)
    browser_test.go:33: Python执行失败: exit status 9009; Python was not found; run without arguments to install from the Microsoft Store, or disable this shortcut from Settings > Apps > Advanced app settings > App execution aliases.
--- FAIL: TestCaptureScopedStorageAndInvalidPaths (0.13s)
    browser_test.go:57:  Python执行失败: exit status 9009; Python was not found; run without arguments to install from the Microsoft Store, or disable this shortcut from Settings > Apps > Advanced app settings > App execution aliases.
FAIL
FAIL	gobot/services/web	0.324s
ok  	gobot/services/workspace	(cached)
?   	gobot/store/allow	[no test files]
ok  	gobot/store/community	(cached)
?   	gobot/store/group	[no test files]
ok  	gobot/store/memory	(cached)
ok  	gobot/store/mood	(cached)
ok  	gobot/store/perm	(cached)
?   	gobot/store/persona	[no test files]
?   	gobot/store/provider	[no test files]
?   	gobot/store/sched	[no test files]
ok  	gobot/store/schema	[no test files]
ok  	gobot/store/session	(cached)
ok  	gobot/store/workspace	(cached)
FAIL
```

`go test ./...` **不是绿的**，红的是 `gobot/services/web` 两个测试，原因是本机环境（`python3` 命中微软商店别名桩），
不是本次改动引入的，且修它超出任务书范围。根因与证据见「未完成 / 卡住」。

```
$ git log --oneline -5
4e281da ci: 增加最小构建与测试流水线
77caa5b refactor(qq): 接入官方 SDK botgo，移除 OneBot/自研转发
a06516f Handle sparse QQ input and recover interrupted model requests
7d6faa0 Add resident QQ merged forward message tool
3fa473e Improve agent responsiveness and add resident QQ output
```

```
$ git status --porcelain
?? TASK-A0.md
?? onebot/
```

上面这条 `git status` 是在写本报告**之前**采集的。写完本报告后，同一命令会多出一行 `?? docs/A0-REPORT.md`
（报告本身不在两个 commit 里，见「排除清单」），其余不变。

补充证据（被忽略的本地产物确实被 `.gitignore` 挡住了，没有混进提交）：

```
$ git status --porcelain --ignored | findstr /b "!!" | find /c /v ""
60
```

这 60 项全部是 `.local.*` 与 `config.yaml`，没有一项被 `git add` 进来（`git diff --cached` 扫描结果见「排除清单」）。

## 改的文件

- `examples/echo/main.go`（+8）：加 `//go:build ignore` 与说明注释，让 `go build ./...`/`go vet ./...` 跳过这个插件源码。
- `examples/groupadmin/main.go`（+54/-233）：同上加 7 行标签与注释；另外 +47/-233 是**我改之前就存在**的未提交改写
  （把示例从旧的"踢人/公告/群名片"能力改成官方平台实际支持的能力），我原样纳入提交，没有改动其中逻辑。
- `.github/workflows/ci.yml`（+39，新增）：最小 build/vet/test 流水线。
- `docs/A0-REPORT.md`（本报告，未提交）。

## examples 为什么选 `//go:build ignore` 而不是补 `func main()`

依据的是两个文件的**实际内容**，不是感觉：

1. 两个文件都以 `var Plugin = func() pluginapi.Plugin { return &echoPlugin{} }` / `return &groupAdminPlugin{}` 的形式
   导出 `Plugin` 变量，其余全部是 `Name/Init/Setup/OnEvent/Tools` 这类钩子方法，**没有任何可执行的入口逻辑**：
   没有 flag 解析、没有配置加载、没有服务启动、没有 `os.Exit`。补一个 `func main() {}` 就是空函数，跑起来什么都不做，
   "示例能跑"会变成假象。
2. `pluginapi/plugin.go` 的接口注释写明：「Plugin 插件需实现的接口, .so 通过符号 "Plugin" 导出」；`go.mod`/仓库文档里
   插件是 `.so`（AGENTS.md：「`services/plugin/` + `pluginapi/` — .so 插件加载。示例在 `examples/`」；
   README.md 第 173 行：「examples/  .so 插件示例(echo/groupadmin)」）。`.so` 插件**必须**是 `package main`
   （`go build -buildmode=plugin`），这正是它们写着 `package main` 却不需要 `main()` 的原因。
   所以 `package main` 不是"写错了"，`//go:build ignore` 是 Go 官方对这种"属于 main 包但不应进入常规构建"的源码的标准做法。
3. 我在两个文件头注释里写明了显式编译方式（`go build -buildmode=plugin -o echo.so ./examples/echo/main.go`）。

**关于任务书提到的 `examples/echo/go.mod`：该文件不存在。** 实测：

```
$ dir /s /b examples
E:\Canmao\examples\echo
E:\Canmao\examples\groupadmin
E:\Canmao\examples\echo\main.go
E:\Canmao\examples\groupadmin\main.go
```

`git ls-files examples` 也只有这两个 `main.go`，历史里没有 `examples/**/go.mod`。所以它们**不是**独立模块，
而是 `gobot` 模块的一部分——这正是 `go build ./...` 会编译到它们并报
`function main is undeclared in the main package` 的原因（修复前实测，见下）。修复前原文：

```
$ go build ./...
exit=1
# gobot/examples/groupadmin
runtime.main_main·f: function main is undeclared in the main package
# gobot/examples/echo
runtime.main_main·f: function main is undeclared in the main package
```

被 `ignore` 排除后，我并没有让它们"失检"，而是显式做了类型检查（确实通过）：

```
$ go vet ./examples/echo/main.go
exit=0
$ go vet ./examples/groupadmin/main.go
exit=0
```

## onebot 调研（只报告，未删，未提交）

事实核对：全仓库 `grep "gobot/onebot"` 只命中文档（`docs/agent-roadmap.md:21`、`TASK-A0.md:21`），**没有任何 Go 文件 import 它**。
`go test ./...` 对它的输出是 `?   	gobot/onebot	[no test files]`，`go build ./...` 会编译它（能过），但它没有任何使用者。

| 文件 | 行数 | 用途 |
|---|---|---|
| `onebot/backend.go` | 59 | 定义 `Backend` 接口（`Name/Status/Actions/Execute/Close`）、`Action`（名称+是否变更+校验函数）、`BackendStatus`、7 个哨兵错误（`ErrOffline/ErrUnsupported/ErrInvalid/ErrDenied/ErrBusy/ErrClosed/ErrUncertain/ErrRequestReuse`），以及一个永远返回 `ErrOffline` 的 `Offline` 空实现。 |
| `onebot/config.go` | 104 | OneBot 服务端配置：`listen/data_dir/token_env/allowed_actions/allow_remote/tls_*/max_clients...`，含严格加载（64KB 上限、`DisallowUnknownFields`、相对路径转绝对）、`Validate()`（只允许字面量 IP、非回环必须 `allow_remote`+TLS、资源上限区间）与 `Token()`（从环境变量取 32~512 字节随机密钥，拒绝 `YOUR_` 前缀占位）。 |
| `onebot/protocol.go` | 88 | OneBot 11 报文层：`request`/`response` 结构、`parseRequest`（禁未知字段、`echo` ≤512B、`request_id` 16~128 位白名单字符）、`validateJSON`（`UseNumber`，深度 ≤32、token ≤16384，拒绝重复键，数字 ID 不过 float64）。 |

**建议**：整包删除。理由：零引用；README/AGENTS 已声明不再依赖 NapCat/OneBot，官方 SDK 已是唯一通道；留着会让人误以为还有 OneBot 入口，
而且它的 `Config.Token()/validateJSON` 等安全逻辑若与官方 SDK 路径重复维护，容易漂移。
**风险**：① 它是 HTTPS/WS 服务端的雏形，若后续有"自建 OneBot 兼容层给第三方客户端用"的计划，删了要重写；
② 删掉后 `go build ./...` 覆盖范围变小（但当前它本来也只是被编译、没被引用）；
③ 单一 commit 删除、不做历史重写的话随时可 `git revert` 恢复，风险可控。
**未执行删除**，等确认。

## 提交内容与排除清单

**commit 1 `77caa5b`**（`refactor(qq): 接入官方 SDK botgo，移除 OneBot/自研转发`，147 files）：
`adapter/`（新增 `qqbot.go/gateway.go/events.go/actions.go`，删除 `onebot.go` 及其测试）、`core/`、`services/*`、`store/*`、
`go.mod`/`go.sum`（新增 `github.com/tencent-connect/botgo v0.2.1`）、`config.example.yaml`、`AGENTS.md`、`README.md`、`docs/*`、
`pluginapi/plugin.go`、`scripts/`、`skills/`、`main.go`。含同批尚未提交的功能代码（interjection / workspace / capture / command_review 等）。

**commit 2 `4e281da`**（`ci: 增加最小构建与测试流水线`，3 files）：`.github/workflows/ci.yml`、`examples/echo/main.go`、`examples/groupadmin/main.go`。

**有意排除、未提交的**：

| 条目 | 原因 |
|---|---|
| `.local.*`（59 项文件/目录，含 `.local.DEPLOYMENT.md`、`.local.deploy-*.ps1`、`.local.login-qr-*.png`、`.local.tools/` 等） | 本机工作产物（部署脚本、登录二维码、探测输出）。`.gitignore` 第 18 行已有 `.local.*`，`git status --ignored` 显示全部为 `!!`（上面 60 项里除 `config.yaml` 外即这 59 项），未被暂存。 |
| `config.yaml` | 含真实 QQ 凭据，AGENTS.md 明令不提交；`.gitignore` 第 10 行已覆盖，`git status --ignored` 显示为 `!!`。只提交占位符版 `config.example.yaml`（`master_id: "YOUR_MASTER_OPENID"`、`app_id: "YOUR_QQ_BOT_APP_ID"`、`secret: "YOUR_QQ_BOT_APP_SECRET"`、`proxy: ""`）。 |
| `onebot/`（59+104+88 行） | 任务书要求"只调研、别删、等确认"，故留在工作树未跟踪状态：既不删也不进历史，确认后一条命令即可删除或提交。 |
| `TASK-A0.md` | 派单文档，不是产品产物，未提交（如需入库请告知）。 |
| `docs/A0-REPORT.md` | 本报告，按任务书只交付文件、不要求入 commit。 |

提交前自查（AGENTS.md「开源提交/推送规范」第 4 条）：

```
$ git diff --check
exit=0            # 只有 LF→CRLF 的 warning，无空白错误
$ git diff --cached -U0 | findstr /r /i /c:"sk-[A-Za-z0-9]"
(无匹配)
```

`app_id`/`secret`/`password` 的命中项全部是结构体字段名、错误文案、测试字面量（`Config{AppID: "APPID", Secret: "SECRET"}`）
或 `YOUR_*` 占位符；额外扫了 `x.x.x.x:port` 形式，除 `127.0.0.1`/`0.0.0.0` 外无命中。

## 未完成 / 卡住

1. **`go test ./...` 在本机是红的（exit=1），红在 `gobot/services/web` 的两个测试。未修。**
   - 事实：`services/web/browser_test.go:33` 与 `:57` 报 `Python执行失败: exit status 9009; Python was not found ...`。
   - 根因（实测）：`Service.pythonCommand()`（`services/web/browser.go:134`）按 `python3` → `python` → `py` 顺序调用
     `exec.LookPath`，本机第一个就命中微软商店别名桩：
     ```
     $ where python3
     C:\Users\Administrator\AppData\Local\Microsoft\WindowsApps\python3.exe
     $ where python
     C:\Python314\python.exe
     C:\Users\Administrator\miniconda3\python.exe
     C:\Users\Administrator\AppData\Local\Microsoft\WindowsApps\python.exe
     $ python3 --version
     Python was not found; run without arguments to install from the Microsoft Store, or disable this shortcut from Settings > Apps > Advanced app settings > App execution aliases.
     $ python --version
     Python 3.14.7
     ```
     即 LookPath 成功但程序是桩，`pythonFixture` 的 `if _, _, err := s.pythonCommand(); err != nil { t.Skip(...) }` 因此不会跳过，
     测试在真跑 worker 时以 9009 失败。**这是环境问题，不是测试逻辑或业务逻辑错误**，换台装了真 `python3` 的机器（如 ubuntu）应能过，
     但我没有条件在这里证明（见建议第 2 条）。
   - 为什么没修：任务书「禁止」段写明"禁止修改任何业务代码逻辑（本任务只碰 examples、.gitignore、CI、git 提交）"，
     而修它要么改 `pythonCommand`（业务代码），要么改测试/加 skip（明令禁止）。所以我停在这里，没有绕过。
   - 需要什么：确认是否允许我按「建议 2」改 `pythonCommand`（改完需补测试），或提供一台 `python3` 可用的验收环境。
2. **CI 未在 GitHub 上真实跑过。** 本机无法触发 Actions（不 push、无网络凭据），只做了 YAML 本地语法/内容自查，
   所以"CI 会通过"我不能声称——尤其是 CI 里的 `go test ./...` 是否在 ubuntu 上全绿，属于未验证。
3. **我误建了一个仓库外的临时文件 `E:\b.out`**（一次 `go build` 输出重定向写错路径）。删除它需要审批且审批超时被拒，
   按"拒绝即不再重试"的规则我没有再试。它不在仓库内、不影响任何验收命令，请手动 `del E:\b.out`。
4. `git log` 里的 commit message 在 cmd 控制台显示为乱码，是本机 GBK 代码页的显示问题；`git cat-file commit 4e281da`
   用 UTF-8 读取确认中文正常，仓库内字节无误。

## 建议（不在本次范围内）

1. **删 `onebot/` 整包**（上面已给理由与风险）。确认后：`git rm -r onebot` + 一个独立 commit 即可。
2. **`pythonCommand` 不要只信 `LookPath`**：命中的可能是商店别名桩。建议探测候选时执行 `<candidate> --version` 并检查退出码，
   或至少优先使用配置项 `web.python`。这属于业务代码改动 + 需补测试，故未动。
3. **统一行尾**：仓库没有 `.gitattributes`，本机 `core.autocrlf=true`，`examples/` 两个文件在 HEAD 里是 CRLF，导致
   `gofmt -l examples` 会把它们列出来（`gofmt -l main.go core/bot.go adapter/qqbot.go` 为空，说明只是这两个文件的既有行尾问题，
   不是本次改动引入；`git checkout` 回 HEAD 版本后依旧如此）。建议加一行 `* text=auto eol=lf` 或在该两文件所在目录加 `.gitattributes`，一次性消除。
4. `TASK-A0.md` 是否入库、`docs/A0-REPORT.md` 是否入库，请明示；我按"派单/报告不入产品仓库"的默认处理留作未跟踪。
5. `docs/agent-roadmap.md` 里把 examples 记为"52 行 / 227 行"，但 HEAD（`a06516f`）里实测是 52 行 / **413** 行：
   227 行是工作树里那份未提交改写版的行数，改完后为 234 行。文档数字建议按实测更新（不在本次范围）。

## 自检清单（AGENTS.md §10）

1. **是否自己跑过全部验收命令？** 是。`go build ./...`、`go vet ./...`、`go test ./...`、`git log --oneline -5`、
   `git status --porcelain` 全部在本机 `E:\Canmao` 实跑，输出为原文（`go test` 是红的，照实贴）。
2. **有没有任何一处输出是推测而非实测的？** 没有。唯一明确标注"未验证"的是 CI 在 GitHub 上的实际运行结果（见「未完成」第 2 条），
   我没有写"CI 应该能过"。文中 `go vet ./examples/*/main.go`、`where python*`、行数与提交统计均为实跑/实读。
3. **有没有改任务书范围外的文件？** 没有。改的只有 `examples/echo/main.go`、`examples/groupadmin/main.go`、新增
   `.github/workflows/ci.yml`、新增 `docs/A0-REPORT.md`。`.gitignore` 检查后确认无需改（已有 `.local.*`），没有动业务代码、没有动 `config.yaml`。
4. **有没有删/弱化任何断言？** 没有。没有改任何 `_test.go`，没有加 `t.Skip`，没有注释掉测试，没有放宽匹配。
5. **报告里出现的每个数字/文件名是否都真实存在？** 是。行数（59/104/88、52/60、413/234、147/3 files）、
   提交 hash（`77caa5b`、`4e281da`、`a06516f`）、退出码（0/0/1）、文件名均来自上面的实测输出；
   `examples/echo/go.mod` 是我**明确写了"不存在"**的那一项，不是笔误。