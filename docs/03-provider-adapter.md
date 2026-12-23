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
  （S256）+ 回环重定向（`127.0.0.1` 随机端口，state 先验且常量时间
  比较、伪造回调不中止授权，超时关闭），系统浏览器打开授权页。
  client_id 由用户自备（桌面应用注册说明见 README），不内置任何
  client 凭据；Google 桌面应用的 client_secret（非机密但 token
  交换/刷新必需）由用户填入、加密落库，Outlook 公共客户端不带
  secret。token 请求带超时；只有 `invalid_grant`（或缺 secret）标
  NeedsReauth，网络/5xx 只报同步失败退避重试；刷新按账号
  singleflight，access token 被服务端撤销时清缓存刷新并重试一次。
- scope：Gmail `https://mail.google.com/`；Outlook
  `https://outlook.office.com/IMAP.AccessAsUser.All`、
  `https://outlook.office.com/SMTP.Send`、`offline_access`。
- refresh token secretbox 加密落库（独立列），access token 只在内存缓存、
  过期自动刷新、轮换的 refresh token 回写；刷新失败同步状态诚实报错并
  提供「重新授权」，绝不静默降级为密码登录。
- IMAP/SMTP 均走 SASL XOAUTH2（`user=<email>\x01auth=Bearer <token>\x01\x01`）；
  授权端点、scope 等服务商私有语义只在 provider 包内。
- 新邮件通知：以文件夹曾成功同步判定（首次同步与 UIDValidity 重建不
  通知，已同步空收件箱首封真新邮件通知）；系统通知 + 未读角标 +
  窗口内通知条；可开关，勿扰默认开（22:00–8:00，顶栏可开关）时段内
  只更新角标不弹窗。

## 8. P17 网络代理

- 拨号层统一收口：IMAP/SMTP（含 IDLE 长连接）与 OAuth token 请求
  （http Transport 的 DialContext）共用同一代理拨号实现
  （`internal/provider/proxy.go`，手写 SOCKS5 与 HTTP CONNECT，
  不新增依赖）。Settings 只带 mailbox 已解析的生效代理。
- SOCKS5：可选用户名/密码认证（RFC 1929），CONNECT 用域名型地址
  （ATYP=3）让代理远程解析 DNS，IP 字面量才用 IP 型；HTTP CONNECT：
  传 `host:port` 域名、可选 Proxy-Authorization Basic。目标域名
  本机不解析。代理主机本身可为域名（本机解析代理地址是必要的）。
- 隧道建立后 TLS 仍端到端（ServerName=目标主机、证书校验不可关闭），
  STARTTLS 同样在隧道内升级。代理握手受同一操作超时预算约束。
- 失败语义：代理连接/认证/隧道任一失败即连接失败并明示原因
  （含代理地址与状态，不含密码），绝不回退直连；队列层按连接类
  失败退避、不计重试次数，与离线语义一致。
- 代理连通测试：经隧道连目标 IMAP 端口，隐式 TLS 先校验握手，
  再读 greeting 一行作为等价验证；STARTTLS 读明文 greeting。

## 7. P7 真实服务器批

- 同步按文件夹流式提交、信封分片（每夹每轮新邮件/老邮件回补各
  500、每批 100、预算检查）：单夹失败不丢整轮，大邮箱渐进完成；
  首次 500 上限之外的老邮件按游标 MinUID 逐轮回补，未读/总数用
  服务器计数（不因上限少报），列表分页加载更多。正文回补后台化
  且单连接批量（一次登录），不拖住 IDLE/手动同步。无 IDLE 时按
  轮询间隔等待，不忙循环；worker 凭据失败退避续跑，重新授权
  唤醒恢复；停用账号立即停 worker（含在跑轮次）。
- LIST 请求 `RETURN (SPECIAL-USE)`，特殊文件夹不靠名字猜（本地化
  名可映射）；`\All`/`\Important`/`\Flagged` 等虚拟系统视图
  排除同步（避免双份正文/计数/搜索），All Mail 不映射 Archive，
  仅作标签型服务器的归档目标。
- 163/126 的 ID 握手：go-imap 解析不了列表形 `* ID (...)` 响应，
  故仅对需要的服务器在原始连接层把该响应改写为 `* ID NIL` 后再
  发 ID 命令（隐式 TLS；STARTTLS 明确报错提示改 993），文档注明。
- 手动配置 IMAP/SMTP 安全模式可分别选 TLS/STARTTLS；normalize
  收紧（邮箱格式、端口范围、host/secret trim、security/authKind
  取值、邮箱大小写不敏感去重）；UpdateAccount 重测连接后保存
  （停用除外），auth_kind 翻转清理残留凭据不变砖；TLS 强制校验证书。
