# 小米音箱设备插件（独立进程插件）

这是 MusicFree 的独立进程设备插件，通过小米 Mina 云 API 接入账号下的多台小爱音箱。插件进程通过 stdio 上的 JSON-RPC 与服务端通信，服务端仍拥有设备身份、状态与队列。

## 模块边界

```
plugin/mf-plugin-device-xiaomi
  ├─ internal/rpc                       本插件自带的 JSON-RPC 协议实现（唯一契约见 ../DEVICE-PLUGIN-ARCHITECTURE.md）
  ├─ internal/xiaomiauth                扫码登录 + 免密码换发（插件与登录助手共用）
  ├─ internal/voice                     语音点播：对话轮询 + 口令识别 + 接管状态机
  ├─ cmd/xiaomi-login                   独立扫码登录助手（在用户电脑上运行）
  └─ (root)                             插件进程（在 MusicFree 服务端运行）
backend/internal/deviceplugin           引擎：进程监管 / 安装 / 发现 / cast 桥接
```

引擎与插件互不 import、无共享模块依赖；两边各自实现同一份线协议，靠文档约定保持一致。插件可独立构建分发，也可用其他语言重写。

## 构建与打包

```bash
cd plugin/mf-plugin-device-xiaomi
chmod +x build.sh
./build.sh                                     # 默认 linux/amd64 linux/arm64 darwin/arm64 darwin/amd64
TARGETS="linux/amd64 linux/arm64" ./build.sh   # 只出 Linux 交付包
```

产出：

- `dist/xiaomi.zip`：上传后台的插件包，**一个包内含全部平台的二进制**
- `dist/xiaomi-login-*`：独立登录助手（`WITH_LOGIN_HELPER=1` 时才构建，legacy）

包内布局：

```
xiaomi/manifest.json                                  entry.platforms 指向下面的路径
xiaomi/bin/<goos>/<goarch>/deviceplugin-xiaomi        每个平台一份静态二进制
```

`manifest.json` 里的 `entry.platforms` 由 `cmd/genmanifest` 依据 build.sh 的平台矩阵自动生成，不可能与包内实际二进制脱节。服务端安装时只认自己 `GOOS/GOARCH` 对应的那一份，**其余平台的二进制解压时直接跳过**（20MB 的包落到磁盘上只有 8.8MB），平台不匹配则在写入任何文件之前就拒绝并提示该包支持哪些平台。

源码目录里的 `manifest.json` 保留 `entry.cmd`，用于“直接 `go build` 出来指给引擎”的开发方式；打包时生成的清单会去掉 `cmd`，改由 `platforms` 寻址。

## 用户操作流程（标准步骤）

**第 1 步：本地扫码登录**（在用户自己的电脑上运行，不在服务器上）

```bash
# macOS Apple Silicon 示例
./xiaomi-login-darwin-arm64 --out ~/xiaomi-creds.json
```

程序打印二维码图片地址和登录页，并尝试用浏览器打开登录页。用**米家 App 扫描二维码并确认登录**。

**第 2 步：复制五项凭据**

登录成功后终端打印：

```
serviceToken: eyJ...
userId      : 12345678
passToken   : ...
deviceId    : ABCDEF1234567890
ssecurity   : ...
```

> `ssecurity` 是 token 自动换发必需的签名材料（小米换发响应不再返回它），**必须一并保存**。旧版登录助手/凭据没有这一项时，token 过期仍需重新扫码。

**第 3 步：在 MusicFree 后台配置**

上传 `xiaomi.zip` → 插件卡片「配置」→ 在**一个 JSON 编辑器**里把五项凭据替换进去 → 保存 → 启用 → 发现设备 → 到「设备管理」查看音箱。配置与凭据在同一个 JSON 中，保存时按 manifest 的 `secretKeys` 自动归类：

```json
{
  "audioId": "1732418460076477549",
  "musicApiModels": [],
  "serviceToken": "eyJ...",
  "userId": "12345678",
  "passToken": "...",
  "deviceId": "...",
  "ssecurity": "..."
}
```

`musicApiModels` / `audioId` 一般保持默认；只有需要 `player_play_music` 的型号才改 `musicApiModels`。凭据会回显在编辑器中（仅管理员可见），删掉某个凭据键再保存即等于清除它。

## 自动换发 serviceToken

插件进程内部实现静默换发，**用户配置一次后无需再手动更新 token**：

- `initialize` 时若未提供 `serviceToken` 但有 `passToken`/`deviceId`，先换发一次
- 任何 API 返回 `401`/`999`（含网关裸 HTTP 401/403）时：用 `passToken`+`deviceId`+`userId` 调 `serviceLogin?sid=micoapi`，`code=0` 后用 `clientSign=base64(sha1("nonce=N&S"))` 请求 `location`，从 `Set-Cookie` 取新 `serviceToken`，更新内存并**只重试一次**原请求
- `S` 取自扫码时保存的 `ssecurity`：小米换发响应不带 ssecurity，缺它则无法算出合法 clientSign
- 并发 401 由 `refreshMu` + token 快照去重，只触发一次网络换发
- `passToken` 也失效时，插件打 error 日志并在卡片显示错误，提示用户重新跑登录助手

续期材料（`passToken`/`deviceId`/`ssecurity`）只作为插件 secret 以 0600 存服务端，**密码从不进入服务端或插件**。

手动续期（可选）：

```bash
./xiaomi-login-darwin-arm64 --renew ~/xiaomi-creds.json --out ~/xiaomi-creds.json
```

## 安全提醒

- `passToken` + `deviceId` 相当于长期通行证，泄露后别人可静默换发 token，请妥善保管凭据文件（助手写入权限 0600）
- 不要把凭据文件传到公网或发给他人
- 如怀疑泄露，在米家 App 中退出登录并重新扫码，旧 token 会失效

## 能力

- 每台音箱注册为一个 `deviceplugin` 协议的 cast 设备，ID 形如 `xiaomi:<deviceID>`
- 支持 PlayURL / Pause / Resume / Stop / SetVolume / Speak(TTS)
- 播放前执行 best-effort 的 hush（打断小爱）；LX05 等型号走 `player_play_music`
- 状态通过 5 秒轮询 `player_get_play_status` 推送

## 语音点播 NAS 曲库（可选）

开启后，用户对小爱说「播放歌曲晴天」等口令时，由插件接管，从用户自己的 NAS 曲库找歌并推送给音箱；小爱自己的回答会被打断。原理：轮询小米云端对话接口读取用户说的话（语音识别仍在小米云端），识别口令后调 MusicFree 搜索 API 找歌。

**启用步骤**：

1. 先在「设置 → 用户 → API Key」为**目标用户**生成 API Key（配哪个用户的 Key，就用哪个用户的曲库搜索和生成播放地址）。
2. 插件配置中加入语音相关字段（默认 `voiceEnabled=false`，须显式打开）：

```json
{
  "voiceEnabled": true,
  "takeoverMode": "observe",
  "apiKey": "<该用户的 MusicFree API Key>",
  "takeoverStrength": "normal",
  "pullIntervalSec": 1,
  "delayToleranceSec": 120,
  "searchLimit": 5,
  "keywords": {
    "播放歌曲": "play",
    "播放音乐": "play",
    "放一首": "play",
    "播放": "play",
    "下一首": "next",
    "上一首": "prev",
    "暂停": "stop"
  }
}
```

3. **先用 `observe` 模式验证**：插件只记录识别到的口令与候选歌，不实际控制音箱。确认识别准确后，把 `takeoverMode` 改为 `takeover` 才真正接管。

**接管流程**（参考 TrackFerry）：记录原音量并静音 → pause + stop 打断小爱 → 从曲库搜索并推送局域网 stream URL → 约 8 秒内每 700ms 回读播放状态，被抢回则最多重推 2 次 → 确认在播后恢复音量；失败也恢复。以「状态回读」为准，接口返回成功不算数。

**说明**：

- 只搜 NAS 曲库；在线音源（LX 等）暂不纳入首期。
- 播放地址形如 `{外部URL}/rest/stream?id=...&apiKey=...`，音箱必须能直连该地址（正确配置「外部服务 URL」且音箱与服务端网络可达）。
- `apiKey` 走 URL query（音箱无法设置自定义 header），与 classic `u+t+s` 认证同信任级别，注意不要外泄。
- 服务端需为包含 query apiKey 认证的版本（本功能配套改动）。
- 同一音箱不能同时被 xiaomusic / TrackFerry 等接管。

## 已知限制

- 小米固件上报的状态/进度不可靠，做的是 best-effort 估计，不作为权威进度
- 一个音箱同一时间只能有一个控制者，启用前请确保 xiaomusic / TrackFerry 等未占用该音箱
- 服务端的 stream URL 必须音箱可达（后台「系统设置 → 外部服务 URL」需正确配置）
- 扫码登录可能触发安全验证（如 `securityStatus=16`），需在米家 App 完成验证后重新扫码
