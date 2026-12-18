# WebNeon V0.1

**让本地 Agent 通过 `wla` 把子任务交给网页版 Neon。** [English](README.md) · [主 Agent 调用指南](docs/host-agent.md) · [CLI 契约](docs/cli-contract.md)

**Windows x64 预览版。** 首次使用请选只含可分享文件的小工作区，发送前核对账号和 Chrome 配置。[权限说明](SECURITY.md) · [故障排查](SUPPORT.md)

唯一推荐的用法是把 WebNeon 当作 **子 Agent**。主会话留在成熟的本地 Agent 里，由它拆分任务、分配权限、调用 CLI、核对结果并向你汇报。不推荐把 WebNeon 用作主线程，也不推荐直接用 GUI 对话。图形界面保留账号配置、连接检查和直接对话入口。

## 桥接过程

例如，一个测试失败了。主 Agent 把定位任务交给 Neon，要求指出相关文件和行号。如果你明确授权执行命令，Neon 还能请求运行测试。WebNeon 在本机执行策略允许的命令，把退出码和输出送回同一个网页会话。主 Agent 收到作业回执和结论，再对照源码、差异和测试结果复核。

扩展在已登录的 Chrome 中操作正常渲染的页面，由网页发出请求。本地服务负责工具执行和作业记录。WebNeon 不把网页会话反代成推理 API，浏览器路径无需另配 API Key。

为什么用网页版：有些账号在所在地区无法使用 Antigravity，仍能使用网页版 Neon。维护者使用时观察到两边的可用额度似乎独立，网页额度足以支持日常委派。地区、套餐和额度以各自账号页面为准。WebNeon 不改变账号权限。

## 安装与接入

需要 Windows x64、WebView2、能使用 Neon 任务模式的 Chrome 账号，以及能运行本地命令的主 Agent。先下载 `webneon-local-agent-windows-amd64.zip` 和 `SHA256SUMS.txt`。完整便携包已包含主 Agent 技能，无需再下载独立技能包。

**交给主 Agent 配置**：把下载目录和下面这段话发给它。

> 请按文件名核对 WebNeon 便携包的 SHA-256，在新的固定目录完整解压。用包内的 CLI 打开桥接向导，按 host-skills/webneon/references/setup.md 引导我加载扩展、登录并选择账号。将完整 webneon 技能注册到你自己的技能目录，已有同名技能时停下。确认能发现该技能，检查就绪状态并只做只读预览，不提交任务。

**自己配置**：核对校验值并解压后，双击根目录的 `Start WebNeon.cmd`。无需修改系统 PATH。

1. 在目标 Chrome 配置中打开 `chrome://extensions`，开启“开发者模式”（Developer mode），点击“加载已解压的扩展程序”（Load unpacked）。用向导的“复制路径”选择包含 `manifest.json` 的 `extension` 文件夹。加载后保留原目录。
2. 在同一配置登录 `gemini.google.com`，确认能使用 Neon 任务模式。保持 Chrome 开启，选择配置、扫描账号并检查目标账号，按需设为激活。默认跳过 Free 账号。顶部显示“可以接收只读任务”即表示桥接已就绪。
3. 点击“复制主 Agent 接入指令”，粘贴到本地主 Agent。确认它能找到 `webneon`，并返回 `readOnly: true`、`context.agentsMd: false` 的预览后，再手动确认。复制和预览均不会派单。不支持 Skill 的主 Agent 可以直接读取[调用指南](docs/host-agent.md)。

### 语言设置

Chrome 和 Gemini 可以分别使用简体中文或英文。扩展弹窗跟随 Chrome 的显示语言，网页操作直接识别页面上的中英文控件。升级后请在没有任务运行时，到 `chrome://extensions` 重新加载与本版配套的扩展。

桌面界面首次打开时跟随 WebView 语言，已有语言设置优先。点击侧栏“语言”（Lang）切换，或在“配置 → 常规与诊断 → 界面语言”中选择“跟随系统”。命令行也可以用 `wla prefs --lang auto` 恢复自动选择，或用 `zh`、`en` 固定语言。在 PowerShell 设置 `$env:WLA_LANG = 'zh'` 后，`wla help`、`wla init` 和 `wla doctor --ready` 提供中文入门提示。JSON、错误码和任务内容保持原样。

### 可选：用 PowerShell 7 安装

在下载目录执行：

```powershell
$zip = 'webneon-local-agent-windows-amd64.zip'
$lines = @(Get-Content ./SHA256SUMS.txt | Where-Object { $_ -match '^[a-fA-F0-9]{64}  webneon-local-agent-windows-amd64\.zip$' })
if ($lines.Count -ne 1 -or (Get-FileHash $zip).Hash -ne $lines[0].Split(' ')[0]) { throw 'Checksum mismatch' }
if (Test-Path ./WebNeon) { throw 'Choose a new install directory' }
Expand-Archive $zip -DestinationPath ./WebNeon
Set-Location ./WebNeon
$env:PATH = "$PWD\bin;$env:PATH"
wla version
wla open
```

命令行用户加载扩展、登录后，依次使用 `wla accounts profiles`、`wla accounts scan --profile <profile-id>`、`wla accounts list`、`wla accounts probe <account-id>`、`wla doctor --ready --preset review --account <account-id>`。请用实际 ID 替换尖括号部分。`wla init` 只诊断当前状态，未配置完成时会返回非零；`init --self-test` 会真实发送消息。

PATH 只对当前终端及其子进程有效。也可以直接提供 `bin/wla.exe` 的绝对路径。[手动注册技能](docs/host-agent.md#install-the-host-skill)时复制整个 `host-skills/webneon`，包括 `references/`，不要复制网页端的 `skills/`。

### 首次真实委派

在只含可分享文件的工作区，把以下请求交给主 Agent：

> 通过 wla CLI 把 README.md 交给 WebNeon 做只读审查，找出安装步骤的遗漏并给出行号。你对照项目文件逐条复核，只汇报确认的问题。不要改文件。

## 权限与恢复

CLI 默认由主 Agent 提供任务指令，跳过自动注入的全局、会话角色和项目规则。技能、桥接协议和工具权限沿用原有模式。加 `--with-agents` 可在启动时加载 `AGENTS.md` 等本地规则。GUI 普通新会话仍默认加载规则。

```powershell
wla run --dry-run --preset shell 'Inspect the test failure.'
wla run --dry-run --preset shell --with-agents 'Inspect the test failure.'
```

预览中的 `context.agentsMd` 表示是否启用规则。已有会话的历史不会被清除，切换模式时请使用新会话。隔离预设加此参数只增加规则，不增加技能或工具权限。详见[规则选择](docs/cli-contract.md#rule-selection)。

| 主 Agent 传入的参数 | 子任务权限 |
|---|---|
| `run --preset ask` | 无本地工具。旧命令 `wla ask` 走另一条对话路径，权限不同。 |
| `run --preset review` | 只读工作区，不执行 Shell。 |
| `run --preset edit` | 允许文件修改，不执行 Shell。 |
| `run --preset shell` | 受本地策略约束，可修改文件、执行真实命令。 |

网页端的技能名称和描述默认合计最多约 2,048 tokens。可在启动服务前设置 `WLA_SKILL_INDEX_BUDGET`，`0` 表示完整索引。`run --dry-run` 的 `context.skillIndex` 显示预计收录和省略的条目数，`context.estimatedTokens` 是本地估算，不含附件、历史、插件和 MCP。隔离预设不注入该索引。详见[预算与预览](docs/cli-contract.md#context-preview-and-skill-budget)。

主 Agent 在提交前保存请求 ID。等待超时用原 ID 继续等；结果未知只查原作业，不补发。[PowerShell](examples/review.ps1)、[Python](examples/review.py) 和 [Node](examples/review.mjs) 审查示例传入原 ID 时只观察，省略 ID 会提交新任务。运行示例前可用 `WLA_EXAMPLE_ACCOUNT` 指定已核对的账号 ID；留空时使用就绪检查返回的账号。

## 限制和记录

- 确认目标配置显示 `buildVerified=true`，遇到账号探测错误时停止。就绪检查、预览和提交都要显式指定同一个账号。详见[故障排查](SUPPORT.md)。
- 本地审批策略默认为 `auto`，允许的操作可能直接执行。扩展默认屏蔽所在 Chrome 配置中的 Gemini 通知。委派前请查看[权限和数据说明](SECURITY.md)。
- 使用 `shell` 前运行 `wla doctor --ready --preset shell --account <id>`。预览的 `localShellDetected` 仅反映调用方环境。服务找不到 Git Bash 或 PowerShell 时，需要命令执行能力的新任务会在受理前返回 `SHELL_UNAVAILABLE`。
- 账号列表和诊断输出默认隐藏完整邮箱。`wla accounts export` 的脱敏结果不可用作还原备份；确需本地备份时用 `wla accounts export --show-emails`，妥善保存，勿发给网页服务。
- 若主动开启扩展令牌认证，请在生成后 60 秒内点击“复制一次”，粘贴到扩展“高级设置”（Advanced）的“桥接令牌”（Bridge Token）栏，点击“保存并重连”（Save & Reconnect）。普通“重新连接”不会保存输入。不要把令牌发给主 Agent。
- 新预设任务不接受 `--slot`。扩展构建不匹配或探测到账号身份变化时暂停派单，请重新加载匹配的扩展、恢复原账号并检查。切换工作区会重建 Shell。
- 受理后的附件若在排队时发生变化，上传前会停止并报错。单独预览不会锁定后续提交的文件。`--pack` 计入 4 MiB 请求限制；音频转码由服务端调用 FFmpeg，强制终止进程可能留下临时文件。
- `jobs resume` 会启动新一轮任务。`--async=false` 在客户端等待新作业，报告相对路径按调用目录解析。连接中断时只观察原作业，切勿重复提交。临时任务跳过持久网页会话正文写入，历史数据、主动保存的报告及网页端历史不受影响。
- 提示词、附件、文件内容和工具输出可能进入网页会话。Shell 使用本机权限，工作区路径检查不提供操作系统级隔离。不要授权读取凭据或无关文件。
- 维护者连续使用超过一周，期间未遇到账号限制。单个使用记录无法估算其他账号的风控概率。自动化仍受平台条款、登录验证和额度限制，遇到验证或限额应停止派单。
- 默认 HTTP 和 WebSocket 端口为 `7543`、`17325`，仅供本机访问。浏览器独立工作窗口可能在屏幕边缘短暂绘制。页面改版可能影响任务。
- 更换版本前，等作业结束，退出旧服务并停用旧扩展。CLI、桌面端和扩展使用同一包。保留 `wla` 命令、`WLA_*` 环境变量、`~/.webllm-local-agent/` 数据目录、`~/.webllm/` 规则和既有请求回执。安装及回滚见[操作说明](docs/cli-contract.md#upgrading-and-rolling-back)。

## 从源码构建

需要 Windows x64、`go.mod` 指定的 Go、Git、PowerShell 7、Python 3.11 和 Node.js 22.12 或更高版本。在源码根目录执行：

```powershell
npm ci --prefix web --no-audit --no-fund
if ($LASTEXITCODE) { throw 'Dependency installation failed' }
./scripts/verify.ps1 -RequireGuides -PackageOutputRoot .
```

验收通过后，`dist/` 中包含便携包、独立主技能包、源码包和 `SHA256SUMS.txt`。便携包用户无需安装构建工具。

WebNeon 是独立项目，与 Google 无隶属关系。[MIT 许可](LICENSE) · [第三方声明](THIRD-PARTY-NOTICES.txt) · [版本说明](RELEASE.md)
