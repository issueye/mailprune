# 自动更新（mygo updater 插件）

P21 接入 mygo 官方 updater 插件
（`github.com/egoist/mygo/plugins/updater`，MIT，与本仓锁定的
mygo v0.10.0 同模块，无新依赖）。MailPrune 界面是原生 UI，
用其 `native` 版更新窗口（无 WebView 依赖），中文文案、Logo 图标。

## 行为

- 启动后约 10 秒、之后每天后台检查一次；发现新版弹出更新窗口
  （发行说明、安装 / 稍后提醒 / 跳过此版本），下载带进度，
  装完提示重启。窗口为插件自带单层窗口，不与应用弹窗叠加。
- 顶栏「更多设置」菜单：**检查更新…**（手动检查，已是最新 /
  检查失败都会明示）、**自动检查更新**开关。发现新版时菜单项
  显示版本号。用户选择存于用户数据目录 `updater.json`。
- 校验：更新包与增量包必须由更新签名私钥签名，应用内置公钥
  验签后才安装；下载只走 HTTPS。更新源为 GitHub Release
  `issueye/mailprune`（`v<版本>` 标签的 latest release 清单）。

## 版本口径（P23）

一个版本、三处一致，缺一发版即被 workflow 拦下：

- `mygo.json` 的 `version`：`mygo build` 与更新清单的版本；
- `internal/version.Version` 默认值：`--version` 与
  `scripts/build.sh` 的版本（与 mygo.json 由其测试守卫一致，
  签名构建经 `MYGO_LDFLAGS` 注入同值）；
- Release 标签 `v<version>`。

发版流程：升两处版本 → `CHANGELOG.md` 写该版本段（更新窗口
展示它，缺段 workflow 报错）→ 提交 → 打标签推送。当前版本
0.2.0（P21 updater + P22 顶栏图标，功能新增故升次版本）。

## 经 GitHub Release 升级（发布侧）

应用读 latest release 的 `update-<平台>.json` 清单
（`https://github.com/issueye/mailprune/releases/latest/download/`），
按清单下载签名更新包/增量包、验签、替换自身并提示重启。
清单与包由 `mygo build -upload` 生成并上传到该版本的**草稿**
Release，人工发布草稿后才成为 latest、应用才看得到。

`.github/workflows/release.yml`（P23）已按此改造，推 `v*`
标签触发，先校验标签=版本，再按签名就绪与否二选一：

- **签名就绪**（mygo.json 有 `updates.publicKey` +
  `updates.github`，且仓库 secret `MYGO_UPDATER_PRIVATE_KEY`
  存在）：先建草稿 Release，三平台并行
  `go tool mygo build -platform … -upload`（macOS 走 macOS
  runner 出 .app/.dmg，Windows 在 Ubuntu 上交叉构建 + NSIS
  安装器，Linux 出 tar.gz/安装脚本等），各自上传安装器、
  签名更新包、增量包与 `update-<平台>.json`。检查草稿后
  人工发布。
- **签名未就绪**：明示跳过签名（job summary + 警告 +
  Release 说明标注），回退旧形态发布六平台单二进制 +
  SHA256SUMS。**这种 Release 没有更新清单，装了旧版的
  应用升不上来**，不会假装可更新。

## 还差维护者三步（密钥，代理不代生成代存）

1. 生成签名密钥对（私钥由维护者保管，**绝不进仓库**，
   `.gitignore` 已挡 `mygo-update.key/.pub`；丢失则已安装
   应用再也收不到更新，泄露则他人可向用户推送代码）：

   ```sh
   go tool mygo keygen   # 默认写到配置目录 mygo/update-keys/
   ```

2. 公钥与更新源写入 `mygo.json` 并提交（`publicKey` 为
   .pub 文件内容）：

   ```json
   {
     "version": "0.2.0",
     "updates": { "publicKey": "…", "github": "issueye/mailprune" }
   }
   ```

3. 私钥存入仓库 CI secret 后打标签发版：

   ```sh
   gh secret set MYGO_UPDATER_PRIVATE_KEY < 路径/mygo-update.key
   git tag v0.2.0 && git push origin v0.2.0
   ```

在此之前构建不带更新：后台不检查，手动点「检查更新…」
窗口会明示此构建无法自更新，不会静默失败。v0.1.0 的既有
Release 资产没有更新清单，老版本升不上来，需手动下载一次
带更新构建的版本（即签名就绪后的首个版本），之后即可
自动升级。

## 边界

- 更新检查/下载不经应用内网络代理设置（插件走系统网络栈）；
  配了代理的用户在直连不可达时检查会失败并明示，不影响邮件
  同步的代理红线（邮件出站仍强制经代理、不回退直连）。
- 应用未做代码签名（Windows SmartScreen / macOS Gatekeeper
  提示与更新验签是两回事），更新验签只保证包来自私钥持有者。
