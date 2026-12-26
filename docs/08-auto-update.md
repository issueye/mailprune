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

## 启用条件（发布侧，缺一不可）

插件靠 `mygo.Updater`，应用必须「带更新构建」：

1. 生成签名密钥对（私钥由维护者保管，**绝不进仓库**；丢失则
   已安装应用再也收不到更新，泄露则他人可向用户推送代码）：

   ```sh
   go tool mygo keygen   # 写出 mygo-update.key / mygo-update.pub
   ```

2. 公钥与更新源写入 `mygo.json`（`publicKey` 为 .pub 内容）：

   ```json
   {
     "version": "0.1.0",
     "updates": { "publicKey": "…", "github": "issueye/mailprune" }
   }
   ```

3. 私钥存入仓库 CI secret `MYGO_UPDATER_PRIVATE_KEY`，发布改走
   `go tool mygo build -platform <平台> -upload`（原生 UI 无需
   Bun；Windows 安装器需 NSIS，macOS 需 macOS runner），它生成
   签名更新包、增量包与各平台 `update-<平台>.json` 清单并上传
   到草稿 Release，发布草稿后已安装应用即可更新。`version`
   字段与标签一致；发行说明取 `CHANGELOG.md` 对应版本段。

在此之前（当前 `scripts/build.sh` 的裸 `go build`、无公钥配置），
构建不带更新：后台不检查，手动点「检查更新…」窗口会明示
此构建无法自更新，不会静默失败。v0.1.0 的既有 Release 资产
（六平台单二进制 + SHA256SUMS）没有更新清单，老版本升不上来，
需手动下载一次带更新构建的版本。

## 边界

- 更新检查/下载不经应用内网络代理设置（插件走系统网络栈）；
  配了代理的用户在直连不可达时检查会失败并明示，不影响邮件
  同步的代理红线（邮件出站仍强制经代理、不回退直连）。
- 应用未做代码签名（Windows SmartScreen / macOS Gatekeeper
  提示与更新验签是两回事），更新验签只保证包来自私钥持有者。
