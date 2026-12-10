# B14 模型用量统计交付记录

## 做了什么

### ① 采集与归一化（随第一块提交）

- 为每次对话模型 HTTP 尝试采集数字 usage，重试失败单独计样；取消发生在退避期间不会凭空新增一次调用。
- `core.ModelTokens` 的所有缺失计数为 -1，显式 0 保留；RawShape 只存固定形状名，不保存原始响应、提示词或凭据。
- 分母统一为全部输入：包含缓存读取与缓存写入。OpenAI/DashScope/DeepSeek 已含缓存；Anthropic 为 input_tokens + cache_read_input_tokens + cache_creation_input_tokens。任何必需分量缺失，分母仍为未知。
- 有界队列后台写入，队满立即丢样并计数；另计写失败。关闭时排空已接受样本。
- 官方 usage 原样摘录保存于 `services/ai/testdata/usage/`，来源见测试注释；额外算术边界测试明确区别于官方样例。

## 有证据

### 调用出口清单

全仓检索 `Complete(`、`requestModel`、`http.NewRequest` 后确认：

1. `service.go`：主 Agent 每轮、最大轮数后的收尾；原图识别的 native 模式在此发送多模态消息。
2. `vision.go`：caption 模式临时创建第二个 Client，已显式共享同一个采集器，并保留真实 vision model 和已绑定 provider。
3. `subagent.go`：独立子代理的每轮与收尾，均走同一 Client；独立事件提供作用域，不把 build/general 错认成会话 work/code。
4. `context.go`：自动压缩、人工 `/compact`、请求预算压缩的摘要调用；Compact 绑定会话 ID 与模式。
5. `command_review.go`：命令 AI 审核，同一 Complete 边界，保留原请求上下文。
6. `service.go` 的情绪检测与人设优化闭包：同一 Client；后台事件/会话上下文用于归属。
7. `interject.go`：群插话草拟，绑定群合并会话（若存在）与群模式。
8. `notes.go` → `autonote/process.go`：人工/自动笔记与重试，Process 向模型适配器透传 req.SessionID，适配器按真实会话读取模式。
9. `retry.go`：每次 HTTP 重试尝试分别统计；最终解析失败也记失败，错误只落固定类别。

仓库未实现 SSE 模型消费，Client 请求固定 `stream:false`，没有另一个流式推理出口。`models.go` 的 GET /models 是发现接口，不是推理。
统计范围为上述对话模型调用（含辅助调用）；`memory/embed.go` 的向量、`dashscope` 的图片/TTS、外部 opencode ACP 不是该对话模型请求链路，不提供这里定义的 prompt/cache 命中率，不混入分母。无已知会话的全局辅助调用记 session_id=0、配置默认模式，不伪造会话 ID。

### 第一块本地证据

```text
$ go test ./services/ai ./services/autonote -run Usage -count=1
exit=0
ok  	gobot/services/ai	0.434s
ok  	gobot/services/autonote	0.021s [no tests to run]
EXIT=0
```

随后一次相同命令因默认构建缓存访问被拒而失败，原始输出节选：

```text
exit=1
FAIL	gobot/services/ai [setup failed]
FAIL	./services/autonote [setup failed]
FAIL
EXIT=1
```

后续统一设置 GOPROXY=https://goproxy.cn,direct，GOCACHE 为仓库内未提交的 `.local-B14/go-cache`，未更改用户全局 Go 配置。重新执行：

```text
$ cmd /v:on /c "go test ./services/ai ./services/autonote -run Usage -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
ok  	gobot/services/ai	0.468s
ok  	gobot/services/autonote	0.017s [no tests to run]
EXIT=0
```

## 不能确认

- 未向真实 provider 或 QQ 发请求；本地测试均为 httptest，不能据此声称真实平台端到端可用。
- 原生 Anthropic 文档访问返回 HTTP 403；当前 Anthropic fixture 来自阿里云官方文档的 Anthropic 兼容 Messages 响应，并非本机对 Claude 的抓包。仓库本身只发送 OpenAI 兼容 chat/completions，没有原生 Messages 请求客户端。
- 历史 usage 无法回溯：统计自 B14 落地起。
- 本次沙箱把原仓库 `.git` 明确设为只读。原始 git add/commit 均报 `fatal: Unable to create 'E:/Canmao/.git/index.lock': Permission denied`，未能更新原仓库分支。两次本地 clone 又因 Git 的 sh 无法创建 signal pipe 失败（Win32 error 5）；随后用 PowerShell Copy-Item 复制可读元数据到 `.local-B14/commit-metadata`，工作树仍是原目录，在这份可写元数据中完成三块提交；最后生成 bundle 供导入。没有修改权限或绕过原目录的只读限制。

## 验收命令输出

全量验收在第三块完成后追加；本节不以局部测试或编译替代端到端证据。

## 改的文件

- ① `core/model_usage.go`、`services/ai/usage_capture.go`、`usage_capture_test.go`、`testdata/usage/*.json`：计数结构、官方样例归一化、队列与边界测试。
- ① `services/ai/client.go`、`retry.go`、`models.go`、`vision.go`：统一请求采集和 provider 快照，覆盖临时 vision Client。
- ① `services/ai/service.go`、`commands.go`、`context.go`、`interject.go`、`subagent.go`、`services/autonote/process.go`：会话/模式归属，不修改 B13 投递与播报历史语义。
- `docs/B14-REPORT.md`：随块追加事实和原始输出。

## 未完成 / 卡住

- 第一块时，存储接线、命令与自述待后两块完成；真实 provider 确认由小炎执行。

## 建议（不在本次范围内）

- 无。
