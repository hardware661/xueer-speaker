# 0002 Fish Audio 声音：Go 里直接调 HTTP，和晓晓并存，失败退回晓晓再退回原声

- 日期：2026-12-17
- 状态：已采用

## 背景

主人听了 Fish Audio 的四个公开声音（温柔动听女声、嘉岚3.0、御女茉莉、AD学姐），觉得比晓晓好听，免费档（`model: s3-pro-free`）就够用，想做进面板可切换、默认「温柔」。

## 决定

- `internal/voice/fish.go`：`voice.Fish` 实现 `voice.Engine`，只用标准库 `net/http` POST `/v1/tts`，`model` 头默认 `s3-pro-free`，`reference_id` 是 Fish 的声音 ID，要 32 kHz / 128 kbit/s 的 mp3（`MP3Duration` 能读）。超时 20 秒。
- 声音目录 `voice.Options()`：四个 Fish（`fish-<id>`）、`edge`（晓晓）、`native`（小爱原声）。面板存的就是这个 id；旧的 `auto` 当成第一种（温柔），`native` 照旧。
- 每条话带自己的声音 id 进 announcer；Fish 失败（网络、key、额度）这条话改用晓晓（`edge`），晓晓也不行才走小爱原声——「叫得出来」的底线不变。
- `XS_FISH_KEY` 可以是 key 本身或 key 文件（线上放 `/run/speaker/fish.key`）；`XS_FISH_VOICES` 选面板列出哪几个；`XS_FISH_MODEL` 切付费档。
- 缓存键是「引擎 + 声音 + 文本」，换声音不串音。每句话在面板记录里写清是哪个声音念的（`says.choice`）。

## 后果

- 多一次外网依赖（Fish 免费档不保证延迟，实测 1.7～4.9 秒）；失败有退回，不会哑。
- 公开仓不含 key；没有 key 时目录里 Fish 照样列出但每句都会退回晓晓——线上必须给 `XS_FISH_KEY`。
