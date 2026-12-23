# 03 · 服务商适配器

## 1. 为什么需要适配器层

IMAP 是标准协议，但各服务商有私有语义：特殊文件夹命名、授权码登录、
ID 命令要求、标签即文件夹等。差异全部收敛在 `internal/provider`，
主干（mail/mailbox/UI）只认中立模型。

## 2. P0 接口

- `Presets() []Preset`：服务商预设（名称、域名后缀、IMAP/SMTP 主机端口安全模式、凭据提示）。
- `PresetForEmail(email) (Preset, bool)`：按域名匹配预设。
- `Tester` 接口：`TestIMAP(ctx, Settings, secret) ([]mail.Folder, error)`、
  `TestSMTP(ctx, Settings, secret) error`。通用实现基于
  emersion/go-imap v2 + go-smtp + go-sasl（纯 Go）；测试用 mock 注入。

## 3. 预设表

| 预设 | IMAP | SMTP | 凭据 |
| :--- | :--- | :--- | :--- |
| Gmail | imap.gmail.com:993 tls | smtp.gmail.com:465 tls | 应用专用密码 |
| Outlook | outlook.office365.com:993 tls | smtp.office365.com:587 starttls | 密码/OAuth（P5） |
| QQ | imap.qq.com:993 tls | smtp.qq.com:465 tls | 授权码 |
| 163 | imap.163.com:993 tls | smtp.163.com:465 tls | 授权码 |
| 126 | imap.126.com:993 tls | smtp.126.com:465 tls | 授权码 |
| iCloud | imap.mail.me.com:993 tls | smtp.mail.me.com:587 starttls | 应用专用密码 |
| 企业邮/手动 | 用户填写 | 用户填写 | 密码/授权码 |

## 4. 新增服务商

只在 provider 包内加预设或私有处理，主干零改动；私有扩展
（如 X-GM-THRID 线程键）映射到 mail 的中立字段，不泄漏到主干。

## 5. P3 发信接口

- `Sender` 接口：`Send`（SMTP AUTH 协商 + MAIL/RCPT/DATA，错误带阶段，
  DATA 阶段失败标 ambiguous 供上层防重复）、`Append`（IMAP APPEND 返回
  UID）、`DeleteMessage`（标记 \Deleted + UID EXPUNGE；无 UIDPLUS 时拒绝裸
  EXPUNGE，避免误删他人已删除邮件，副本保留并报错）。非 UTF-8 邮件（GBK/GB18030/Big5/windows-1252 等）经 x/text 转码为 UTF-8 落库与索引。
- MIME 构建在 mailbox 层用 go-message（multipart、附件 base64、
  中文主题/文件名 RFC 2047/2231 编码）；发送副本不含 Bcc 头，
  已发送/草稿副本含 Bcc。

## 6. P5 OAuth2 与通知

- Gmail / Outlook 预设支持 OAuth2（`auth_kind=oauth2`）：授权码 + PKCE
  （S256）+ 回环重定向（`127.0.0.1` 随机端口，state 校验，超时关闭），
  系统浏览器打开授权页。client_id 由用户自备（桌面应用注册说明见 README），
  不内置任何 client secret。
- scope：Gmail `https://mail.google.com/`；Outlook
  `https://outlook.office.com/IMAP.AccessAsUser.All`、
  `https://outlook.office.com/SMTP.Send`、`offline_access`。
- refresh token secretbox 加密落库（独立列），access token 只在内存缓存、
  过期自动刷新、轮换的 refresh token 回写；刷新失败同步状态诚实报错并
  提供「重新授权」，绝不静默降级为密码登录。
- IMAP/SMTP 均走 SASL XOAUTH2（`user=<email>\x01auth=Bearer <token>\x01\x01`）；
  授权端点、scope 等服务商私有语义只在 provider 包内。
- 新邮件通知：同步发现收件箱新 UID 且非首次全量时通知（系统通知 +
  未读角标 + 窗口内通知条）；可开关，勿扰时段内只更新角标不弹窗。
