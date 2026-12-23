# AGENTS.md

MailPrune 协作红线。参考 AdaPrune 的工程纪律，违反即回滚。

## 1. 架构红线

- `internal/mail`（及未来的 `internal/sync`）不得出现服务商标识或私有线格式：
  提交前 `grep -rniE "gmail|outlook|x-gm|qq\.com|163\.com|icloud" internal/mail internal/sync` 必须为空（目录不存在时跳过）。
- `internal/provider/**` 不得 import `internal/store`、`internal/mailbox`、`ui`。
- UI 只调 `internal/mailbox` service，不直接碰 store 与协议库：`ui` 不得
  import `internal/store`（视图类型经 `internal/mailbox/types.go` 转出），
  提交前 `grep -rn 'internal/store' ui --include='*.go' | grep -v _test`
  必须为空。
- 新增服务商只在 `internal/provider` 内加预设/私有处理，主干零改动。

## 2. 安全红线

- 账号凭据必须 secretbox 加密落库；出参恒掩码；日志与错误消息禁止打印凭据、
  Authorization、邮件主题与正文（日志敏感字段脱敏兜底、按大小轮转）。
- IMAP/SMTP 强制 TLS，证书校验不可关闭，禁止明文回退。
- 配置了代理时所有出站连接（IMAP/SMTP/OAuth token/连接测试）必须经
  代理，代理失败明示原因、绝不静默回退直连；目标域名由代理远程
  解析。代理密码与账号凭据同等对待（加密落库、掩码出参、不入日志）。
- HTML 邮件默认不加载远程图片；附件文件名防路径穿越。

## 3. 失败语义

- 同步失败不谎报「已同步」；状态区分未同步/同步中/失败/已同步。
- 发信语义：DATA 前失败可退避自动重试（连接类不计次数）；DATA 阶段中断/
  投递不确定绝不自动重发，标 uncertain 待人工确认；已投递后 Sent APPEND
  只重试 APPEND、不重发。
- 连接测试失败不保存账号，错误原样呈现（不含凭据）。

## 4. 提交自检

- `gofmt -l .` 为空；`go vet ./...` 通过；`go test ./...` 全绿；红线 grep 干净。
- 一个里程碑一个提交，标题带阶段编号（如 `P0: 账号与连接测试`），
  说明含改动范围、契约影响、验证方式；新依赖写明理由。
- 设计变更先改 `docs/`，再改代码。
