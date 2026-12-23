# Windows 托盘 XueerSpeaker.exe

电脑上的雪儿 speaker：托盘图标、右键菜单、左键打开的面板窗口（WebView2）。真正连服务器、播报、调系统音量的是同目录的 `xueer-speaker-pc.exe`（Go，`cmd/xueer-speaker-pc`）。托盘用 `-engine` 把它当子进程跑，通过标准输入输出通信：

- 托盘 → 引擎：一行 `pause` 或 `resume`。暂停电脑播报就是断开连接，服务器会把播报全交给音箱。
- 引擎 → 托盘：状态每变一次，输出一行 JSON，如 `{"connected":true,"paused":false}`。引擎退出后，托盘 5 秒后重启它。

菜单里的歌名、播放键、音量用电脑钥匙直接请求服务器：`GET /pc/status`、`POST /pc/music/{pause,resume,next,stop}`、`POST /pc/play`、`POST /pc/volume`。请求走 Windows 系统代理。

开机时如果连接未就绪，引擎最多等 15 秒接收连接响应头，断线后释放闲置连接，重新按当前系统代理连接。重试从 2 秒逐步退避到 1 分钟；暂停再恢复可立即重试。连续返回 403 时仍需检查服务端访问策略，不会绕过门禁。

播报期间只调低同一输出上其他活动应用的音量，500 毫秒检查一次新出声的应用。用本次登录会话的 `Local\Xueer.AudioDuck` 和雪耳互斥，退出播放时先恢复音量再交接。

同一批已排队的电脑播报只降低一次音量。服务端在最后一句收到回执后，经原来的事件流发 `: speech-idle` 注释，旧引擎会忽略。先升级服务端，再升级电脑引擎。句间如果开始听写或下一句取音频失败，立即交还音量；断线没收到结束通知时，最多等 6 秒兜底，不是每句固定等 6 秒。

播报期间独立检查雪耳的听写状态（每 150 毫秒），状态上报卡住或长连接重连也能在本机中断播报。

## 文件（`%LOCALAPPDATA%\xueer-speaker\`）

| 文件 | 内容 |
| --- | --- |
| `XueerSpeaker.exe`、`xueer-speaker-pc.exe` | 托盘和引擎 |
| `server.txt`、`pc.key` | 服务器地址和电脑钥匙；第一次运行时填，托盘菜单「连接设置…」可以改 |
| `pc.log` | 引擎日志 |
| `duck.json` | 临时音量恢复记录（音频会话标识的摘要和原音量），恢复后移除；异常退出时下次启动重试 |
| `panel-profile\` | 面板窗口的浏览器数据（面板登录） |
| `Runtime\` | WebView2 Loader |

开机自启写在 `HKCU\Software\Microsoft\Windows\CurrentVersion\Run\XueerSpeakerPC`。

## 构建

用 Windows 自带的 .NET Framework C# 编译器，不用另装 SDK。在 WSL 里：

```bash
python3 pc/fetch-sdk.py     # 下载 WebView2 SDK 到 pc/vendor/（版本和 SHA256 锁在 packages.lock.json）
powershell.exe -NoProfile -ExecutionPolicy Bypass -File "$(wslpath -w pc/build.ps1)"   # → pc/dist/XueerSpeaker.exe
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -H windowsgui" -o pc/dist/xueer-speaker-pc.exe ./cmd/xueer-speaker-pc
```

在 Windows 上直接跑 `pc\build.ps1` 也可以。Release 里的压缩包由 GitHub Actions 用同样的步骤打包。

升级：先退出托盘（它会等引擎念完当前这句再退），覆盖两个 exe，再启动 `XueerSpeaker.exe`。

自测：`xueer-speaker-pc.exe -once 某个.mp3` 会播放一遍然后退出，输出 `played ok`。
