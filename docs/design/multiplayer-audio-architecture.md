# 多人语音：接入形态、路径与缺口

> v0.2 · 2026-11-26
> 替代 v0.1。v0.1 只写了三条路，且把「借播放器」当兜底；本文按仓库实际代码重写，结论收窄为一句话：
>
> **组织能力（匹配、房间、回合）全在我们手里，一直不是问题；唯一的缺口是「往对端设备播一段不是 TTS 的原声」，而它在灵矽内部已有零件，只是没接出来。**

## 1. 三层关系

```mermaid
flowchart LR
    BOX["盒子<br/>ESP32 · 小智协议"] <-->|"WS 常连接"| LX["灵矽 linxdv0<br/>会话 · ASR · LLM · TTS"]
    LX <-->|"call_app / Emit / SetState"| APP["App 实例<br/>每个 agent+device 一个"]
    APP <-->|"HTTP + API Key"| BE["我们的后端<br/>匹配 · 房间 · 回合 · 音频中转"]
    LX -->|"MCP 工具"| MCP["story-relay-mcp"]
    MCP <--> BE
```

三层的职责边界：

| 层 | 负责 | 不负责 |
| --- | --- | --- |
| 盒子 | 遵循小智协议，配网后连灵矽；收音、播放 | 不知道游戏存在，不参与匹配 |
| 灵矽 | 会话、ASR、声纹、LLM、TTS、设备连接 | 不知道谁跟谁玩，不知道轮到谁 |
| App + 我们的后端 | 进房、匹配、席位、发言权、局面、原声分发 | 不碰设备连接，不做语音识别 |

**关键**：匹配不需要灵矽配合。App 实例一启动就向我们的后端登记，在线池在我们手里。这是从第一版就成立的事实，全程没有被推翻。

## 2. 期望逐条对照

以「唤醒 → 进大厅 → 匹配 → A 说话其他人听到」这条流程为准：

| # | 期望 | 现状 | 结论 |
| --- | --- | --- | --- |
| 1 | 盒子是硬件，遵循小智协议，配网连灵矽 | 全程未改固件、未改地址、未改协议 | ✅ 成立 |
| 2 | 我们是一个 App 服务 | 是 App，但按当前可行的形态，是**进程内 system app + 独立后端**，不是独立部署的第三方服务 | ⚠️ 有偏差，见 §4 |
| 3 | 唤醒灵矽 → 进游戏大厅 → 启动游戏 | `call_app` 拉起 App，`Accept` 切姿态，进入沉浸态 | ✅ 有完整先例（meeting） |
| 4 | 匹配，并知道其他设备也在玩 | 在线池在我们后端，按 gameID 分池，凑够即配 | ✅ 成立 |
| 5 | A 说话，同房间其他人**同时**听到 | 做不到「同时」；只能做到「随即」（差 1~4 秒），或等灵矽补一个下行（差 <1 秒） | ❌ 唯一真缺口 |

**一句话**：五条里四条成立，卡住的只有第 5 条的「同时」两个字。

## 3. 已经排除的路

记在这里是为了避免重走。每条都对应仓库里的一段代码。

| # | 路 | 音频怎么走 | 排除理由 |
| --- | --- | --- | --- |
| 1 | 灵矽内部转发 | 灵矽把 A 的帧直接转给 B 的连接 | `SendAudio` 是 `*Conn` 方法（`server/handler.go:373`）；`session/function.go:851` 注明 *no cross-device lookup*；`server.go:399` 只有 `GetSession(sessionID)`，无 device 反查 |
| 2 | 自建网关直连 | 盒子改地址连我们，我们转发 | 已实测跑通（`internal/gateway`），但盒子只有一条连接，给了我们等于从灵矽拔出：会话、ASR、LLM、TTS 全断，Buddy 死 |
| 3 | 透传代理 | 盒子连我们 → 我们连灵矽，上行帧复制一份给对端 | 技术上可行，但有三个硬伤：播放通道抢占、人声上送会被 ASR 抢答、Buddy 知情延迟一棒。且要长期替灵矽养一层设备接入 |
| 4 | 外部 App + 音频下行 | App 收帧，App 直接写设备 | **入口不存在**，见 §4。这是当前最优形态，但要等灵矽 |
| 5 | App + 事后拉录音 | 说完取 `audioUrl`，让对端 `linx_play` | 能通，退化成整句，2~4 秒；依赖 LLM 决定播；会插一句「正在播放」；媒体通道被压 15% |
| 6 | App + 实时 HTTP 流 | 边说边编 MP3，公网流，播放器边拉边播 | 延迟可到 1 秒，但要求公网可达、要求外部 App 能调播放器；且身份错配（人声塞进音乐通道） |

**第 5、6 条不是错，是过渡。** 它们是「借灵矽自己的播放器当那条下行」——能用，但借来的东西要还。

## 4. 为什么形态只能是进程内 system app

两条代码事实：

**① 外部 App 入口不存在。**
`linxdv0/internal/app/linx/linx.go:51` 是 `const transportReady = false`。`Run()` 直接返回错误，实例永远不会 live，`Infos()` 返回 nil，不投影到 Directory。整个 JSON-RPC transport 是一个 seam。

**② 灵矽自己做 App 也没走外部运行时。**
`docs/apps/meeting/meeting-linx-client-design.md:11`：

> 使用 `system.Host`（进程内 system app）实现，**不依赖外部 linx app 客户端：goplus/linx 外部执行客户端仍在开发中，第一版不可用**

所以形态不是我们选的，是当前唯一存在的一条：

| | 外部 App | 进程内 system app |
| --- | --- | --- |
| 现在能 live 吗 | 不能 | 能 |
| 上行音频 | 协议未落地 | `Audio(AudioParams)` 已跑通 |
| 发版 | 独立 | 跟灵矽 |
| 代码归属 | 自己仓库 | **进 xrobotd 仓库** |
| 迁移成本 | — | 见 §10 |

这是一个合作关系决策，不是技术决策：**选 system app，等于代码交出去、节奏跟着对方走。**

## 5. meeting 是模板：已有与缺失

`linxdv0/internal/app/system/meeting/` 共 12 个文件，完整跑通「App 收上行 PCM → 分片 → 传自己的后端」。

| 需要的能力 | meeting 的做法 | 我们 |
| --- | --- | --- |
| 收上行 PCM | `audio.go:15` `Audio(ctx, AudioParams)`，按 60s 封片 | 直接复用 |
| 实例身份 | `InstanceID = agentID/deviceID`，同时用于后端数据归属 | 直接复用 |
| 独立后端 | `app/meeting` 独立服务 + `meeting.api_key` | 直接复用形态 |
| 音频格式声明 | 创建会议时传 `audio_format`（16k/16bit/mono） | 直接复用约定 |
| 沉浸态挂起 ASR | `AudioOnlyFocus`：无文本消费者 → 跳过 ASR | 直接复用 |
| 姿态切换 | `Accept(calls, streams)` 原子声明 | 直接复用 |
| 状态投影 | `SetState` → `<context_state>` | 直接复用 |
| **向设备播 PCM** | **没有**。它只 `Emit` 文本让 TTS 念 | **唯一缺口** |

**结论：我们的游戏 App ≈ meeting + 一个下行。**

## 6. 缺口有多小：证据链

「播一段非 TTS 音频」在灵矽内部不是新能力，只是没暴露：

1. **能建独立通道**：`speech.Output.NewChannel(cfg)`（`speech/speech.go:343`），通道数无上限。
2. **能写任意 PCM**：`Channel.StreamAudioStart(label)` / `StreamAudio(pcm)` / `StreamAudioEnd() → SendWaiter`（`speech/channel.go:93-108`）。注释明确：*accepts arbitrary-length PCM chunks and internally reframes them*。
3. **能指定人声优先级**：`ChannelConfig.Category = CategoryDialogue`，不会吃到 `CategoryDialogue → CategoryMedia 0.15` 那条 duck 规则（`speech/category.go:29`）。
4. **已有真实调用**：`session/preset_audio.go:34-43` 的 `streamPresetPCM` 就是这三步。注意它是**整段一次写入**（预设音频是完整文件），我们要的是**边收边写**——`StreamAudio` 本身支持分次写入，只是没有先例用过。

也就是说，灵矽要做的不是「开发一条音频下行」，而是「把已有的通道接到 system app 的 Host 上」。

## 7. 三个必须按产品约束接受的事

### 7.1 混音之后不可分离

`speech/category.go:3-5` 写明：Category 只影响音量压低，不影响打断、通道数、生命周期。

所有通道在灵矽内部**混成一路**再下发设备。因此：

- 能做：让游戏这一路停止参与混音，清掉服务端剩余数据；
- 做不到：把已经混入、已经进入盒子缓冲的那一小段游戏原声单独抽走，同时 Buddy 的声音毫发无损。

**产品约束**：A 说话时，B 的 Buddy 不能正在说话。这靠排班解决，不靠 Abort 隔离。

### 7.2 回执只有「估算」

| 档 | 依据 | 一期 |
| --- | --- | --- |
| 服务端发完 | `SendWaiter` | 有 |
| 估算播完 | `pacer.go:154` `waitUntilPlaybackLikelyDone` | **用这个** |
| 设备确认播完 | 需要设备回执协议 | 预留，不指望 |

**一期验收写法**：交棒基于估算，误差约一个设备缓冲（~600ms）。不要写「B 听完才开始计时」——现有能力支撑不了，写进验收就是给自己挖坑。

### 7.3 沉浸态下 ASR 挂起

`AudioOnlyFocus` 的语义是：焦点面为空且只有音频流 → 跳过 ASR。这是 meeting 录音时「说话不触发回答」的机制。

对我们是好事：游戏中的语音不会被 Buddy 接走。但它同时意味着**孩子说话时 Buddy 是聋的**，认知只能靠 `SetState` 回灌，不能靠它自己听。

## 8. 两步走

### 第一步：借播放器，现在就能跑

system app 在信任范围内，`DeviceCall` 可用（`session/app_deps.go:35` 的 `TODO(app-security)` 限制的是外部不可信 runtime）。所以：

```
A 的音频帧 → 我们后端 → 编码 MP3 → 公网 HTTPS 地址
                                      ↓
                         B 的 App 调 DeviceCall 播这个地址
                                      ↓
                         linx_play 拉流、解码、下发 B 的盒子
```

- 能听到，粒度是「说完即传」，实测待定，估计 1~4 秒；
- **仍然需要公网**：不是给 App 接入用，是给灵矽播放器拉音频用。system app 省掉的是「App 端点」，不是「音频地址」；
- 已知代价：人声被塞进 `CategoryMedia`，Buddy 一开口压 15%；`linx_play` 全局单实例，A 和 C 同时说话只会听到后触发的那个；`linx_stop` 是全局停，无法只停这一次。

### 第二步：换成原声下行

把「给个地址让它拉」换成「直接写 PCM」：

```
A 的音频帧 → 我们后端 → 目标格式 PCM → B 的 App → Host 下行 → 复用 speech 通道 → B 的盒子
```

- 延迟降到设备缓冲量级（~600ms）；
- MP3 编码、公网流、15% 压低、全局单实例，四个问题一起消失；
- 前面所有东西不动，只换出口。

## 9. 给灵矽的诉求

> 可直接转发。

**标题**：system app 需要「向本实例设备播放原始 PCM」的下行能力

**背景**：

- meeting 已跑通上行（`Audio` 收 PCM、分片、传后端），证明 system app 这条路可行；
- 游戏大厅需要下行：房间内 A 说话，B、C 同时听到 A 的原声；
- 底层能力已存在（`speech.Output.NewChannel` + `Channel.StreamAudio*`，`preset_audio.go` 是真实调用），但没有暴露给 system app 的 Host。

**诉求**：

1. 在 `app.Host` 上增加一个下行能力，供 system app 调用，向**本实例绑定的设备**播放原始 PCM。
2. 形态是三段式流，不是一次性提交：开始（声明格式）→ 多次写入 → 结束或打断。
3. 音频格式由调用方声明（`sample_rate / channels / sample_width`）。若与设备协商参数不一致，明确返回错误，不做隐式转码（沿用现有保守风格）。
4. 可单独打断本次播放，不影响 TTS 与其他通道。
5. 返回结果需标明确认依据：服务端发完 / 估算播完 / 设备确认播完，三档中至少给前两档。
6. 明确与 Buddy TTS、通话共用设备音频时的切换行为由谁负责。

**建议的内部落点**（供参考，不构成约束）：

```go
// app.Host 新增
PlayPCM(ctx context.Context, p PCMFormat) (PCMStream, error)

type PCMFormat struct {
    SampleRate  int    // 16000
    Channels    int    // 1
    SampleWidth int    // 2
    Category    string // "voice" | "media"
}

type PCMStream interface {
    Write(pcm []byte) error   // 任意长度，内部重分帧
    End() (SendWaiter, error) // 发送完成
    Abort() error             // 只停本条
}
```

不用传 `instanceID`：Host 方法本身绑定当前 App 实例，实例与 `agentID/deviceID` 是一一对应的。跨实例播放不在需求内。

**验收**：

1. system app 能向本实例设备播放一段 PCM，设备听得到；
2. 播完之后 Buddy 正常 TTS 不受影响；
3. 中途 Abort 后设备停止播放，其余通道不受影响；
4. 连续两次播放，第二次能正确打断第一次；
5. 格式不一致时返回明确错误，不静默失败。

## 10. 待确认

| # | 问题 | 影响 |
| --- | --- | --- |
| 1 | 设备是否已有「播完」回执，还是只能估算 | 交棒精度，是否需要设备协议改动 |
| 2 | 游戏进行中，对端 Buddy 正在说话时怎么处理 | 混音不可分，只能排班或等 |
| 3 | 两个孩子在同一个物理空间时的回声 | 产品层面需要「戴耳机」还是别的方案 |
| 4 | system app 的代码归属与发版流程 | 合作关系决策，决定第一步能不能启动 |
| 5 | 迁移到外部 runtime 的实际成本 | 见下 |

**关于迁移**：meeting 文档 §13 写了「保持 App 逻辑包不变，仅替换 Host 实现」。这在同仓 Go 包的前提下成立；如果将来外部 runtime 用独立进程、独立语言，传输层、生命周期、状态管理都要重做。**不要把这句话当成免费迁移的承诺。**

## 版本记录

| 版本 | 日期 | 内容 |
| --- | --- | --- |
| 0.2 | 2026-11-26 | 按仓库实际代码重写：形态收窄为 system app，六条路归档，缺口定位到 Host 下行，给出可转发的诉求 |
| 0.1 | 2026-11-26 | 初版：三条路、七个自建服务、透传与下行的讨论 |
