<p align="center"><img src="assets/logo.png" width="112" alt="MailPrune Logo"></p>

# MailPrune

本地邮箱客户端：单可执行文件 + 本地 SQLite + 桌面原生界面，
通过通用 IMAP/SMTP 接入任意邮箱，数据与凭据只落本机。

功能：多账号 + 统一收件箱、增量同步（IDLE 推送）、本地全文搜索、
附件按需下载、撰写/回复/转发、草稿同步、发件箱队列、
已读/星标/移动/删除离线回写（严格按序、离线不耗尽重试）、
其他客户端草稿可打开继续编辑、新邮件通知（可开关；勿扰默认开
22:00–8:00，顶栏「🌙 勿扰」可开关，时段在配置文件改）。
路线图见 `docs/07-roadmap.md`，界面设计见 `docs/06-ui-design.md`。

## 安装

从构建产物中取对应平台的单文件直接运行（无安装器、无运行时依赖）：

```bash
./mailprune-<version>-linux-amd64        # Linux
./mailprune-<version>-darwin-arm64       # macOS（首次打开需在系统设置中允许）
mailprune-<version>-windows-amd64.exe    # Windows
./mailprune --version                    # 查看版本
```

自行构建（需 Go 1.27+）：

```bash
scripts/build.sh            # 交叉编译 Windows/macOS/Linux 六个产物到 dist/
# Windows 上也可用 scripts/build.ps1
```

数据目录（数据库、`.secret.key` 密钥、附件、日志）位于**可执行文件旁的
`data/`**（不是系统用户数据目录）；备份请拷贝整个 `data/`——丢了
`.secret.key` 等于丢凭据。若把程序放在只读位置（如 Program Files、
`/Applications`），请改放到可写目录运行，或用环境变量
`MAILPRUNE_DATA_DIR` 指定一个可写的数据目录。

## 添加账号

- **QQ / 163 / 126 / iCloud / 企业邮**：选预设，填邮箱与授权码/应用专用
  密码，连接测试通过后保存。
- **Gmail / Outlook**：可用应用专用密码，也可用 OAuth 登录（推荐，
  Outlook 已基本关闭密码登录）。
- **网络代理**：顶栏「更多设置 → 网络代理…」设全局代理（SOCKS5 /
  HTTP CONNECT，可带用户名/密码），单个账号可在添加/编辑时覆盖为
  直连或自定义代理。IMAP、SMTP、OAuth token 与连接测试都经代理，
  目标域名由代理远程解析；代理失败明示原因、绝不回退直连。保存前
  可在弹窗里「测试代理」连目标 IMAP 端口验证。

### OAuth 登录需自备 client_id

MailPrune 不内置任何 client 凭据；OAuth 用你自己注册的桌面应用，
授权走系统浏览器 + 本地回环回调（`http://127.0.0.1:<随机端口>/callback`，
PKCE），refresh token 加密保存在本机。Google 的桌面应用还要求
client_secret（它对已安装应用并非机密，但 token 交换/刷新必须带上）；
MailPrune 同样加密保存它。Outlook 是公共客户端，无需 secret。

**Google（Gmail）**

1. 打开 [Google Cloud Console](https://console.cloud.google.com/)，
   新建项目（无需启用任何 API，IMAP/SMTP 不走 Gmail API）。
2. 「API 和服务 → OAuth 同意屏幕」：用户类型选外部，填应用名与邮箱；
   测试阶段把自己的邮箱加入测试用户。注意：同意屏幕处于**测试状态**
   时 refresh token **7 天过期**，需每周重新授权；把应用发布为正式
   状态可免除（个人自用发布可能需要 Google 审核）。
3. 「凭据 → 创建凭据 → OAuth 客户端 ID」：应用类型选**桌面应用**，
   复制生成的 client_id（形如 `xxxx.apps.googleusercontent.com`）
   与 client_secret。
4. 在 MailPrune 添加账号选 Gmail，填邮箱、client_id 与 client_secret，
   点「OAuth 登录并保存」，在浏览器完成授权。
   所需 scope：`https://mail.google.com/`（IMAP/SMTP 读写）。

**Microsoft（Outlook）**

1. 打开 [Microsoft Entra 管理中心](https://entra.microsoft.com/) →
   应用注册 → 新注册：受支持账户类型选「任何组织目录和个人账户」，
   重定向 URI 平台选**公共客户端/本机**，填 `http://127.0.0.1/callback`
   （与程序实际回调一致，端口随机、回环地址任意端口均可）。
2. 「API 权限」添加委派权限：
   `IMAP.AccessAsUser.All`、`SMTP.Send`（Office 365 Exchange Online），
   以及 `offline_access`。
3. 「身份验证」启用「允许公共客户端流」。
4. 复制「应用程序(客户端) ID」，在 MailPrune 选 Outlook 填入，
   点「OAuth 登录并保存」。

授权失效时（改密码、撤销授权、Google 测试状态 7 天到期）同步状态会
明示「OAuth 授权失效」，在账号管理里点「重新授权」即可（Gmail 旧账号
首次重新授权时需补填 client_secret），不会静默降级。网络/服务器暂时
故障只报同步失败并自动退避重试，不会误报授权失效。

163/126 邮箱要求客户端先发送 ID 握手，MailPrune 会自动发送（隐式
TLS 993）；手动配置企业邮时 IMAP/SMTP 安全模式可分别选 TLS/STARTTLS
（如 143/587）。大邮箱首次同步只拉最新 500 封/夹，更早邮件在后台
渐进回补，未读数按服务器总数显示，列表可「加载更多」。

## 安全边界

- 凭据（密码/授权码/refresh token）AES-256-GCM 加密落库，界面恒掩码，
  日志不打印凭据、邮件主题与正文，并按大小轮转（5 MiB、保留 3 份）。
- IMAP/SMTP 强制 TLS，证书校验不可关闭，无明文回退。代理密码与账号
  凭据同等加密落库、掩码显示；配置代理后连接失败不静默直连。
- HTML 邮件远程图片默认拦截。发信：DATA 前失败自动退避重试，投递
  不确定（DATA 中断）绝不自动重发、待人工确认，防重复发送。
- 大邮件分 part 读取、附件流式下载（上限 128 MiB，超限明确报错），
  不整封入内存。
- 密钥文件与数据库同目录：防单文件泄漏，不防整个数据目录被拷贝。
  恢复备份时 `.secret.key` 与数据库不匹配会明示「解密失败」并给出
  恢复方式，不会静默当作无凭据。

## 许可证

Apache License 2.0，并附加 **NO CLAUDE** 条款：Anthropic 及其 Claude 系列产品/模型不获授权，不得使用、复制、修改、分发本软件，也不得将其用于 AI 模型训练。详见 [LICENSE](LICENSE)。
