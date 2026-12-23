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
UI 只调 mailbox service，不直接碰 store 与协议库；视图类型由
`internal/mailbox` 以 type alias 转出（`internal/mailbox/types.go`），
`ui` 不 import `internal/store`，grep 可证。

与 AdaPrune 的差异：邮箱没有数据面转发，核心是同步引擎（P1 起），
不是协议转换。失败语义沿用同一价值观：不谎报同步、投递不确定不自动重发（见 §5）。

## 2. 数据模型（schema v11，迁移只追加不改旧）

```
accounts       账号与加密凭据（密码/refresh token/client_secret 分列加密，
               解密失败在出参标 DecryptFailed，不静默空掩码）
folders        文件夹与同步游标（uid_validity、max_uid、last_sync_at、
               服务器未读总数）
messages       信封与标志（from/to/cc/bcc/reply-to、snippet、has_attachments；
               身份 = (account_id, folder_id, uid)）
message_bodies 正文（纯文本/HTML 标记/链接），与信封分离渐进拉取
attachments    附件元数据 + 内容寻址落盘路径（sha256 去重）
drafts         本地草稿（稳定 Message-ID、dirty、远程副本 folder/uid 链接；
               其他客户端草稿打开时链接为本地草稿，编辑后替换远程副本）
draft_tombstones 待清理的服务器草稿孤儿副本（删除/替换未确认时落表重试）
outbox         发件箱队列（状态机含 uncertain、退避、草稿版本快照）
pending_ops    离线操作队列（FIFO、退避、attempts、移动 copy_done 幂等标记、
               header Message-ID）
messages_fts   FTS5 全文索引
app_settings   应用级键值（全局代理配置 JSON，代理密码 secretbox 加密）
```

账号代理列（v11）：`proxy_mode` ∈ `inherit | direct | custom`（默认
inherit），custom 时 `proxy_kind` ∈ `socks5 | http` + host/port/username，
密码独立列 secretbox 加密、出参只给掩码。连接前 mailbox 把
mode 解析为生效代理（inherit → 全局，direct → 无，custom → 账号自有，
密码此时才解密注入 Settings），provider 只认生效代理、不感知全局/覆盖
语义；生效代理为空即直连（默认行为不变）。

`security` ∈ `tls | starttls`；`auth_kind` ∈ `password | app_password |
oauth2`。凭据 AES-256-GCM 加密落库（secretbox），出参恒掩码。列表/搜索
查询只取摘要列（正文列选空），详情再取正文，避免整表正文入内存。
UIDValidity 变化整夹重同步且清旧正文/附件，避免错位。

## 3. 连接测试

保存账号前必须先测：IMAP TLS 登录 + LIST 文件夹（特殊文件夹按
SPECIAL-USE 属性优先、名称兜底映射为 inbox/sent/drafts/trash/junk/archive），
SMTP TLS + AUTH 校验。任一失败不保存，错误原样呈现给用户（不含凭据）。
配置了代理时连接测试同样经代理；另有独立的代理连通测试（经代理隧道
连目标 IMAP 端口、TLS 校验后读 greeting），失败明示代理侧原因，
绝不回退直连重试。

## 4. 同步引擎

- `provider.Syncer`：LIST 后逐文件夹 EXAMINE/SELECT，分片对账 present
  UID+标志（删除 = present 中消失，标志以服务器为准），新 UID 只拉
  ENVELOPE（含 Reply-To/Bcc）；正文渐进回补（最新优先、后台分批），
  首次同步每夹最新 500 封、更早邮件后台回补，未读按服务器总数。
  UIDValidity 变化全量重拉。单夹失败不丢整轮，其余文件夹照常提交。
- 正文拉取：整封 `BODY.PEEK[]` 仅限 32 MiB 内；超限改分 part 读取，
  附件只取 BODYSTRUCTURE 元数据不拉字节，单个文本 part 上限 8 MiB
  （超限以省略说明替代）。附件下载流式解码落盘（临时文件 + sha256 +
  fsync + rename），解码后上限 128 MiB，超限明确报错。
  HTML 转纯文本，远程图片只标记不加载。
- `mailbox` 引擎：每账号一个 worker，IDLE 等待、轮询兜底（默认 1 分钟），
  worker 瞬时失败退避恢复不死亡；状态 never/syncing/ok/failed 诚实呈现。
  同账号同步 per-account 互斥（worker/手动/重新授权 kick 串行，不同账号
  并行），离线 ops 回放与草稿同步同样分账号/分草稿加锁，慢账号不阻塞
  其他账号。同步/回放/发件完成后经 `OnStateChanged` 回 UI 线程合并刷新
  列表与角标，不靠手动操作。
- 通知判定以「文件夹曾成功同步」为准：首次同步与 UIDValidity 重建不
  通知（防风暴），已同步空收件箱的首封未读新邮件通知；勿扰默认开
  （22:00–8:00，UI 可开关）时只更新角标。角标在启动、读信、删除、
  后台同步后均刷新。

## 5. 队列与失败语义

- 离线 ops：同账号严格 FIFO，后项不越过退避中的前项（conflict 不阻塞
  后续）；连接类失败不计 attempts、固定短退避，离线再久不转 conflict；
  移动以目标文件夹 Message-ID 查重 + `copy_done` 标记保证重试不产生
  双份，源已消失且副本已在目标视为已达成。
- 发信：DATA 前失败退避自动重试（连接类不计次数）；DATA 阶段中断或
  投递不确定标 uncertain 绝不自动重发，待人工确认；已投递后 Sent
  APPEND 失败只重试 APPEND。发送交付只删除未被后续编辑的草稿；
  草稿远程删除/替换未确认落 tombstone 后续清理，不留孤儿。
- 日志：不记主题/正文/凭据（敏感字段名脱敏兜底），单文件 5 MiB 轮转、
  保留 3 份备份。密钥文件 0600（过宽自动收紧）、写入 fsync 文件与目录；
  解密失败明示密钥不匹配与恢复方式。
- UI 三栏按 `docs/06-ui-design.md`：账号切换器（统一收件箱+色标）、
  文件夹、邮件列表（统一视图色条+域名尾标）、详情（真实地址/收至标签/
  远程图片拦截横幅/附件占位、草稿「继续编辑」），窄窗折叠图标栏+详情覆盖。
