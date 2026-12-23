# 02 · 架构

## 1. 分层与依赖方向

```
ui ──▶ mailbox（业务层）──▶ provider（预设/协议适配）──▶ IMAP/SMTP 库
                │                      │
                ▼                      ▼
              store（SQLite）        mail（中立模型，纯类型）
app = 组装根：paths/config/secretbox/store/provider/mailbox 一次接线
```

硬性约束见 AGENTS.md：`internal/mail`（及未来的 `internal/sync`）不得出现
服务商标识；`internal/provider/**` 不得 import store/mailbox/ui；
UI 只调 mailbox service，不直接碰 store 与协议库。

与 AdaPrune 的差异：邮箱没有数据面转发，核心是同步引擎（P1 起），
不是协议转换。失败语义沿用同一价值观：不谎报同步、不自动重发。

## 2. 数据模型（P0 只有 accounts，后续表见路线图）

```sql
accounts(id, email UNIQUE, display_name, provider_kind,
  imap_host, imap_port, imap_security, smtp_host, smtp_port, smtp_security,
  auth_kind, secret_encrypted, enabled, created_at, updated_at)
```

`security` ∈ `tls | starttls`；`auth_kind` ∈ `password | app_password | oauth2`（预留）。
凭据 AES-256-GCM 加密落库（secretbox），出参恒掩码。

后续：folders / messages / message_bodies / attachments / outbox /
pending_ops / sync_state / messages_fts。邮件身份 = (account_id, folder_id, uid)，
uid_validity 变化整夹重同步；正文与附件分离，附件按需下载、文件系统内容寻址。

## 3. 连接测试

保存账号前必须先测：IMAP TLS 登录 + LIST 文件夹（特殊文件夹按
SPECIAL-USE 属性优先、名称兜底映射为 inbox/sent/drafts/trash/junk/archive），
SMTP TLS + AUTH 校验。任一失败不保存，错误原样呈现给用户（不含凭据）。

## 同步引擎（P1 落地）

- `provider.Syncer`：LIST 后逐文件夹 EXAMINE，全量 present-UID+标志对账
  （删除 = present 中消失，标志以服务器为准），仅新 UID 拉
  ENVELOPE+BODY.PEEK[]；UIDValidity 变化全量重拉，首次同步每夹上限
  最新 500 封。HTML 同步时转纯文本，远程图片只标记不加载，附件只记元数据。
- `mailbox` 引擎：每账号一个 worker，同步后 IDLE 等待，IDLE 不支持或
  断开则轮询兜底（默认 1 分钟）；状态 never/syncing/ok/failed 诚实呈现，
  失败不谎报已同步。store 以事务对账（upsert 新邮件、刷标志、删消失 UID）。
- UI 三栏按 `docs/06-ui-design.md`：账号切换器（统一收件箱+色标）、
  文件夹、邮件列表（统一视图色条+域名尾标）、详情（真实地址/收至标签/
  远程图片拦截横幅/附件占位），窄窗折叠图标栏+详情覆盖。
