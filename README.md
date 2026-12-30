# 弹幕聚合

弹幕聚合把 NovaEmby 的多个弹幕源收在一处。插件按电影名称和年份，或剧名、季号与集号匹配弹幕，再通过 NovaEmby 提供给播放器。弹幕缓存可关闭。

> **最新正式版 0.1.33** · [下载 danmaku-aggregate-0.1.33.zip](https://github.com/484198xx/novaemby-danmaku-aggregate/releases/download/danmaku-aggregate-v0.1.33/danmaku-aggregate-0.1.33.zip) · [发布说明](https://github.com/484198xx/novaemby-danmaku-aggregate/releases/tag/danmaku-aggregate-v0.1.33)
>
> 主分支保留 0.2.1 开发版。构建正式版请使用 [0.1.33 标签](https://github.com/484198xx/novaemby-danmaku-aggregate/tree/danmaku-aggregate-v0.1.33)，详细设置见[正式版使用说明](https://github.com/484198xx/novaemby-danmaku-aggregate/blob/danmaku-aggregate-v0.1.33/README.md)。

## 0.1.33 更新日志

- **自动接入**。Hills、SenPlayer、Rex、CapyPlayer 和 WWPlayer 支持免填弹幕 API。管理员配好来源后，登录媒体库并打开播放器的弹幕开关即可。
- **片名与期号**。支持繁简转换和中外文别名。综艺匹配不到时，可按媒体库明确标注的期号查分集目录，排除预告、花絮和错误分段。
- **AI 别名补查**。默认关闭。可接入自建或兼容 Chat Completions 的服务，仅用于建议片名。每次共用查询最多请求模型一次，服务商可能收费。
- **播放与诊断**。改善关闭缓存时的并发播放和快速聚合，空结果不写缓存。请求日志分开显示播放器响应、各来源耗时和模型调用情况。

## 0.1.25 更新日志

- 宽屏并排显示弹幕来源与播放器诊断，手机可从顶部直接查看请求日志。来源较多时，电脑默认显示前三个，手机默认显示前两个，展开即可编辑其余来源。
- 地址框默认隐藏路径和查询参数，点击或用键盘聚焦可查看完整地址。三种聚合策略并排显示，修改后统一保存。
- 配置填错时在对应行提示。保存失败会保留输入，区分读取与写入错误，服务器提供请求编号时可据此排查。
- 请求详情按同一次查询中各来源的匹配和读取耗时绘制对比条。开播、收到请求以及 HTTP 响应分开显示。

## 0.1.24 更新日志

- 新增「快速聚合」。并发查询弹幕源，首批弹幕到达后最多再等 1 秒。晚到的弹幕合并进缓存，供下一次请求使用。

## 0.1.23 更新日志

- 诊断页版本号旁新增「检查更新」。点击会立即查询 GitHub，显示有新版、暂无更新或检查失败。

## 0.1.22 更新日志

- 可开启或关闭播放弹幕缓存，并按分钟设置保留时长。过期文件会自动清理。
- 诊断页顶部显示当前版本，发现新正式版时可以打开发布页。
- 整理诊断页上半区，按弹幕源近期耗时自动分配回退等待时间。

## 0.1.17 更新日志

- 请求日志按影片或分集归组，每页显示 8 组。支持片名和编号搜索、异常筛选，并可查看单次记录。
- 共用上游查询时可跳到发起请求。单次弹幕响应上限提高到 16 MiB，超出解析条数或文本限额时抽样保留可用弹幕。

## 0.1.11 更新日志

- 在「弹幕来源」的每个 API 地址旁添加「并发上限」，可设为 1–8，已有和新建来源默认 4。
- 各源独立排队，保存即生效。命中缓存时直接返回弹幕，排队超时会单独记录。

## 0.1.10 更新日志

- 播放取弹幕时，将访问上游的并发查询上限从 8 降至 4。每次上游 HTTP 请求最多等待 12 秒。

## 0.1.8 更新日志

- 「请求日志」按 NovaEmby 账号分组，显示头像、用户名和最近活动。同名账号用用户 ID 区分。
- 展开账号可查看开播和弹幕请求。再展开单次请求，可按时间查看匹配过程、缓存、上游结果、弹幕条数和 HTTP 状态。
- 缺少账号身份的请求归入「未识别用户」。插件启动和单源测试记录放在「系统与测试」。

## 安装和配置

1. 在已激活插件功能的 NovaEmby 0.17.48 或更新版本中打开「插件 → 上传安装」，上传 [`danmaku-aggregate-0.1.33.zip`](https://github.com/484198xx/novaemby-danmaku-aggregate/releases/download/danmaku-aggregate-v0.1.33/danmaku-aggregate-0.1.33.zip) 并启用。ZIP 内含 Linux amd64 和 arm64 两种入口。已有 0.1.4 或更早版本时，先完成下面的升级步骤。
2. 打开左侧「插件 → 弹幕播放诊断」，在「弹幕来源」逐个添加公益或自建的弹弹play兼容 API。名称可选，地址请保留上游需要的路径前缀和访问码。最多配置 8 个源。
3. 只有一个来源时直接保存。添加多个来源后，选择「合并去重」「快速聚合」或「按优先级回退」，再点击「保存来源」。回退模式从上到下寻找第一个有弹幕的源。

### 从 0.1.4 或更早版本升级

1. 先上传 [`danmaku-aggregate-0.1.5.zip`](https://github.com/484198xx/novaemby-danmaku-aggregate/releases/download/danmaku-aggregate-v0.1.8/danmaku-aggregate-0.1.5.zip) 过渡版并确认正在运行。打开「弹幕播放诊断」，确认原有来源已列出且页面提示已备份旧配置。
2. 再上传当前版本。来源和策略统一在「弹幕播放诊断」管理。播放器手动接入密钥和缓存选项在「配置」管理。NovaEmby 会丢弃从配置表单移除的旧键，过渡版会先把来源和策略迁入插件数据目录。[NovaEmby 插件开发教程](https://github.com/Mzxya/novaemby-plugins/blob/main/docs/插件开发教程.md#L423-L431)

插件出厂时的弹幕源列表为空。配置的是弹幕服务 API 的基础地址，例如 `https://danmaku.example.net/访问码`。这个地址下应提供诸如 `/api/v2/match` 和 `/api/v2/comment/{episodeId}` 的接口。任意视频网站链接和单个 XML 文件地址不能直接填在源列表里。

接入 Danmu API 时，在「弹幕来源」选择「添加来源」，把已运行实例的 API 基础地址粘贴到新行并保存。地址保留实例给出的访问码，末尾有无 `/api/v2` 均可。Danmu API 内部启用了哪些平台，就由该实例提供对应的弹幕数据。[Danmu API 使用指南](https://github.com/huangxd-/danmu_api#api食用指南)

## 播放器接入

### 播放器从媒体服务器自动取弹幕

目前 **Hills、SenPlayer、Rex、CapyPlayer 和 WWPlayer** 支持免填弹幕 API。管理员在 NovaEmby 配好弹幕源后，用户登录媒体库、打开播放器的弹幕开关，即可在匹配到正片且来源有弹幕时看到弹幕。请使用支持从媒体服务器取弹幕的播放器版本。

其他播放器要实现同样的效果，需要在播放时使用媒体服务器地址、已有登录凭据和影片 ID 主动请求弹幕，并渲染返回的内容。

Hills Windows 请求 `GET /emby/api/danmu/{id}?option=GetJsonById`，插件返回按来源分组的 Emby 弹幕 JSON。`GET /api/danmu/{id}/raw` 返回 B 站格式的 XML，可供其他播放器接入。普通用户的媒体读取会使用 NovaEmby 播放事件确认用户和媒体的关联。管理员登录后可直接按条目请求。[Hills 官方下载](https://hills.im/zh-hans/) · [Emby 弹幕 JSON 参考](https://github.com/fengymi/emby-plugin-danmu/blob/main/Emby.Plugin.Danmu/Core/Controllers/DanmuController.cs#L83-L124)

### 播放器手动接入（选填）

支持「弹弹play 兼容 API」的播放器（如 Yamby / Entryway）可在「弹幕来源」或「自定义弹幕 API」添加一次聚合地址，再打开弹幕开关。之后增删或更换上游源只需修改 NovaEmby 插件设置。

在插件设置中填写「播放器手动接入密钥」，再把以下地址填入播放器的「自定义弹幕 API」。把服务器地址和密钥替换为你的实际值。

```text
https://你的-NovaEmby-地址/api/danmu-source/你的接入密钥
```

这个地址提供搜索、自动匹配、剧集详情和弹幕接口。播放器连的是插件的聚合入口。之后更换上游源只需改插件设置。不同播放器第一次使用自定义弹幕 API 时各自填一次这个地址。留空接入密钥可关闭该入口。密钥放在地址中，分享地址等同于分享接入权限。

Yamby Android 可在「设置 → 弹幕 → Danmaku API」添加上面的地址。首次验证时，在播放中手动搜索一个已知有弹幕的作品并选中该来源。地址末尾无需加 `/api/v2`。[Yamby 接入示例](https://docs.misaka10876.top/%E5%AE%A2%E6%88%B7%E7%AB%AF%E9%85%8D%E7%BD%AE#yamby)

## 接口缺口

「弹幕播放诊断 → 播放器诊断 → 接口缺口」读取 NovaEmby 的「未实现接口」统计，列出实际调用过的路径、方法、客户端、最近出现时间和次数。可切换查看所有接口，并复制路径交给维护者。时间和总次数是按接口汇总的，可能包含安装插件前的历史调用。

每个播放器的最近开播日志也会显示插件是否捕获到了对应弹幕请求。只有开播记录时，无法从插件推断客户端需要哪个路径。弹幕请求已到插件但上游匹配失败时，具体错误仍在下方「请求日志」。

### 用 Hills 排查播不出弹幕

1. 确认插件已升级并启用，然后在 Hills 打开弹幕显示，重新播放一部作品。Hills 使用媒体服务器自带弹幕接口时，沿用现有 NovaEmby 登录。若使用 Hills 的自定义弹幕 API 手动搜索，在弹幕设置中选用上面的聚合地址。
2. 在 NovaEmby 的「插件 → 弹幕播放诊断」刷新日志。查看最近一次播放有没有进入插件。`/api/danmu/{id}` 的请求会标明返回的是 Emby 分组 JSON、XML 还是链接。也可以按请求编号查看和复制这次请求的记录。
3. 用「单源测试」选择第一个源，输入相同片名，剧集可带上 `S01E02` 这样的季集号。再选第二个源，用同一个片名测试。测试直接查询选中的上游，结果会显示匹配失败、没有匹配、匹配到但无弹幕或实际弹幕条数。

如果 NovaEmby 的「未实现接口」统计有记录，先对照最后触发时间和本次升级后的诊断日志。播放器诊断会关联播放前最多 12 秒内收到的同一媒体请求。展开「请求日志」可按请求编号查看 HTTP 状态、上游匹配情况和弹幕条数。命中缓存时本次播放可以直接返回弹幕，单源测试仍会独立查询上游。

0.1.33 的单源测试共用 22 秒时限。超时时，日志会区分连接阶段、等待响应头和读取响应体等情况。插件从 NovaEmby 继承代理设置。诊断页保留本次运行的最近 240 条记录，重启会清空。日志记录来源序号、步骤和结果。

## 版本范围

首版支持弹弹play兼容 API、电影和季集的匹配、弹幕缓存及 B 站 XML 返回。NovaEmby 自带网页播放器需要自身具备弹幕渲染支持。自动读取接口和自定义 API 的客户端兼容性以实际播放器版本为准。

[NovaEmby 插件开发教程](https://github.com/Mzxya/novaemby-plugins/blob/main/docs/插件开发教程.md) · [弹弹play兼容 API 和播放器配置示例](https://github.com/huangxd-/danmu_api#api食用指南) · [Hills 弹幕 API 配置](https://docs.misaka10876.top/%E5%AE%A2%E6%88%B7%E7%AB%AF%E9%85%8D%E7%BD%AE#hills)

## 从源码构建

需要 Go 1.24 或更新版本。构建 0.1.33 正式版前，请先检出上述正式版标签。插件使用 NovaEmby 官方 Go SDK 和打包工具。

~~~sh
go test ./...
go run github.com/Mzxya/novaemby-plugins/tools/mkrepo check -plugin plugins/danmaku-aggregate
go run github.com/Mzxya/novaemby-plugins/tools/mkrepo build -plugin plugins/danmaku-aggregate -out dist
~~~
