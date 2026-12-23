# MailPrune

本地邮箱客户端：单可执行文件 + 本地 SQLite + 桌面原生界面，
通过通用 IMAP/SMTP 接入任意邮箱，数据与凭据只落本机。

功能：多账号 + 统一收件箱、增量同步（IDLE 推送）、本地全文搜索、
附件按需下载、撰写/回复/转发、草稿同步、发件箱队列、
已读/星标/移动/删除离线回写、新邮件通知（可开关、勿扰时段）。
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

数据目录（数据库、`.secret.key` 密钥、附件、日志）位于系统用户数据目录下
的 `data/`；备份请拷贝整个数据目录——丢了 `.secret.key` 等于丢凭据。

## 添加账号

- **QQ / 163 / 126 / iCloud / 企业邮**：选预设，填邮箱与授权码/应用专用
  密码，连接测试通过后保存。
- **Gmail / Outlook**：可用应用专用密码，也可用 OAuth 登录（推荐，
  Outlook 已基本关闭密码登录）。

### OAuth 登录需自备 client_id

MailPrune 不内置任何 client secret；OAuth 用你自己注册的桌面应用
client_id，授权走系统浏览器 + 本地回环回调（PKCE），refresh token
加密保存在本机。

**Google（Gmail）**

1. 打开 [Google Cloud Console](https://console.cloud.google.com/)，
   新建项目 → 启用 **Gmail API**。
2. 「API 和服务 → OAuth 同意屏幕」：用户类型选外部，填应用名与邮箱；
   测试阶段把自己的邮箱加入测试用户（或发布应用）。
3. 「凭据 → 创建凭据 → OAuth 客户端 ID」：应用类型选**桌面应用**，
   复制生成的 client_id（形如 `xxxx.apps.googleusercontent.com`）。
4. 在 MailPrune 添加账号选 Gmail，填邮箱与 client_id，
   点「OAuth 登录并保存」，在浏览器完成授权。
   所需 scope：`https://mail.google.com/`（IMAP/SMTP 读写）。

**Microsoft（Outlook）**

1. 打开 [Microsoft Entra 管理中心](https://entra.microsoft.com/) →
   应用注册 → 新注册：受支持账户类型选「任何组织目录和个人账户」，
   重定向 URI 平台选**公共客户端/本机**，填 `http://localhost`。
2. 「API 权限」添加委派权限：
   `IMAP.AccessAsUser.All`、`SMTP.Send`（Office 365 Exchange Online），
   以及 `offline_access`。
3. 「身份验证」启用「允许公共客户端流」。
4. 复制「应用程序(客户端) ID」，在 MailPrune 选 Outlook 填入，
   点「OAuth 登录并保存」。

授权失效时（改密码、撤销授权）同步状态会明示「OAuth 授权失效」，
在账号管理里点「重新授权」即可，不会静默降级。

## 安全边界

- 凭据（密码/授权码/refresh token）AES-256-GCM 加密落库，界面恒掩码，
  日志不打印凭据与邮件正文。
- IMAP/SMTP 强制 TLS，证书校验不可关闭，无明文回退。
- HTML 邮件远程图片默认拦截；发信失败不自动重发，防重复发送。
- 密钥文件与数据库同目录：防单文件泄漏，不防整个数据目录被拷贝。
