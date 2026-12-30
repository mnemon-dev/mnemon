# Mnemon Memory — 用法与参考

[English](../USAGE.md) · **中文**

> 你不需要自己运行 Memory 命令 — agent 会在 Hook 和 Skill 指引下执行。本文档介绍根命名空间下的 Memory CLI（`mnemon`），供理解能力、调试和高级手动操作使用。关于独立会话索引库与结构化记忆库，请参阅 [`mnemon-index`](index-README.md) 与 [`mnemon-horizon`](horizon-README.md)。

---

## Memory 根标志

以下根标志用于配置 Memory 命令：

| 标志 | 默认值 | 说明 |
|---|---|---|
| `--store <name>` | (自动) | 命名记忆体（覆盖 `MNEMON_STORE` 和 active 文件） |
| `--data-dir <path>` | `~/.mnemon` | 基础数据目录 |
| `--embed-model <name>` | `nomic-embed-text` | 嵌入模型（覆盖 `MNEMON_EMBED_MODEL`） |
| `--readonly` | `false` | 打开不可变的 Memory 数据库快照；拒绝写命令且不创建 WAL 文件 |
| `--version` | | 打印版本并退出 |

`--readonly` 适用于只读挂载上的静态数据库快照。它会拒绝修改 Memory
数据的命令，并禁用 recall 计数器和 oplog 等附带写入。请勿用它跟随由另一个
进程持续修改的数据库；不可变快照会有意忽略并发 WAL 更新。
`--data-dir` 接受文件系统路径，包括 Windows 盘符路径和相对于当前目录的路径。
Mnemon 会在内部解析并编码只读 SQLite 文件 URI，无需手动添加 `file:` 前缀。

---

## CLI 升级

通过推荐的 npm 方式安装后，可以升级到 npm `latest` 指向的版本：

```bash
mnemon update
```

在调用 npm 前，npm 启动器会确认当前软件包确实属于同一个全局 npm
prefix。若 `mnemon` 来自 Homebrew、`go install`、源码构建、其他 Node 包管理器
或另一个 npm prefix，命令会以 fail-closed 方式退出，避免静默产生第二份安装。
首次迁移请执行 `npm install --global @mnemon-dev/mnemon@latest`，并确保 npm
全局 bin 目录中的 `mnemon` 在 `PATH` 中优先。

升级只替换 CLI 包，不会修改 Memory 数据，也不会静默改写已安装的宿主集成。
当某个版本的 release notes 明确要求刷新集成时，再重新运行 `mnemon setup`。

---

## Memory 设置

将 mnemon 部署到 LLM CLI 环境中。安装后首先运行此命令。

```bash
# 交互式：检测环境并安装（项目本地）
mnemon setup

# 用户级安装（所有项目）
mnemon setup --global

# 非交互式：仅指定目标
mnemon setup --target claude-code
mnemon setup --target codex
mnemon setup --target cursor
mnemon setup --target zcode --global
mnemon setup --target minimax-code
mnemon setup --target trae
mnemon setup --target qoder
mnemon setup --target qoderwork
mnemon setup --target codebuddy
mnemon setup --target workbuddy
mnemon setup --target kimi
mnemon setup --target opencode
mnemon setup --target openclaw
mnemon setup --target pi
mnemon setup --target nanobot --global
mnemon setup --target hermes
mnemon setup --target alma

# 自动确认所有提示（CI 友好）
mnemon setup --yes

# 移除 mnemon 集成
mnemon setup --eject
mnemon setup --eject --target claude-code
```

| 标志 | 默认值 | 说明 |
|---|---|---|
| `--global` | `false` | 安装到用户级配置而非项目本地（ZCode 生命周期 hooks 必须使用；MiniMax Code 安装到 `~/.minimax/`；Nanobot 推荐安装到 `~/.nanobot/workspace/`；Pi 安装到 `~/.pi/agent/`；Hermes 安装到 `~/.hermes/`；QoderWork 安装到 `~/.qoderwork/`；Kimi Code 安装到 `~/.kimi-code/` 或 `$KIMI_CODE_HOME/`；OpenCode 安装到 `~/.config/opencode/`；Alma 固定使用 `~/.config/alma/`） |
| `--target <name>` | (自动检测) | 目标环境：`claude-code`、`codex`、`cursor`、`zcode`、`minimax-code`、`trae`、`qoder`、`qoderwork`、`codebuddy`、`workbuddy`、`kimi`、`opencode`、`openclaw`、`nanobot`、`pi`、`hermes` 或 `alma` |
| `--eject` | `false` | 移除 mnemon 集成 |
| `--yes` | `false` | 自动确认所有提示 |

### OpenCode

安装的 plugin 支持 OpenCode v2（已验证 2.0.18）和 v1.18.29 及以上版本。
更早的 v1 加载器可能要求函数导出，无法使用共用的 `server`/`setup` 入口，
请先升级 OpenCode。

更新 Mnemon 后，在项目中重新运行 `mnemon setup --target opencode --yes`；
若原来是用户级安装，则加 `--global`。完成后重启 OpenCode。只更新 Mnemon
二进制不会替换已安装的 `.opencode/plugins/mnemon.js` 或
`~/.config/opencode/plugins/mnemon.js`。

请确保 OpenCode 的 `PATH` 能找到 `mnemon`。该 plugin 使用两种 OpenCode
运行时均提供的 Node 子进程 API，无需单独安装 Bun。Unix 和 Windows 均支持
原生可执行文件和标准 npm 安装。npm 安装会直接定位对应平台的二进制，
确保超时时能终止记忆命令。

每次模型请求前，recall 会加入最新的用户消息。工具续调用复用本轮 recall，
不会重复插入；新一轮用户消息会刷新 recall。缓存按 session 隔离，最多保留
128 个 session，并在 plugin 卸载时清空。Compaction 会收到持久记忆指引，
shell 命令会收到 `MNEMON_OPENCODE=1`。CLI 不可用或调用失败不会阻断对话，
每次调用的超时上限为五秒。

### Pi

更新 Mnemon 后，在项目中重新运行 `mnemon setup --target pi --yes`；若原来是
用户级安装，则加 `--global`，然后启动新 Pi session 或运行 `/reload`。
项目配置写入 `.pi/`；用户级配置使用非空的 `PI_CODING_AGENT_DIR`，否则使用
用户目录下的 `.pi/agent/`。该变量支持原生路径和 `~/` 路径，安装与卸载使用
同一目录。Windows 上即使未设置 `HOME`，也会使用用户 profile 目录。

Pi 读取独立的 `~/.mnemon/prompt/pi/guide.md`，或
`$MNEMON_DATA_DIR/prompt/pi/guide.md`，通过自身的 bash 工具直接执行记忆命令。
其他集成继续使用共享的 `prompt/guide.md`；安装任一宿主不会覆盖另一份指引。
Pi 不会回退到旧的共享指引，请重新运行 setup 安装新文件。

请确保 Pi 的 `PATH` 能找到 `mnemon`。扩展在 Unix 和 Windows 上均支持原生
可执行文件及标准 npm 全局或本地安装，会直接定位 npm 的平台二进制，不调用
shell 或 `.cmd` shim。状态查询上限为五秒，输出上限为 256 KiB。查询缺失或
失败时不阻断对话，并显示通用的记忆启用提示。

---

## Memory CLI 命令

### 核心命令

```bash
# Remember — 存储新洞察（仅跳过内容完全相同的记忆，保留不同内容）
mnemon remember "选择 Qdrant 而非 Milvus 做向量搜索" \
  --cat decision --imp 5 --entities "Qdrant,Milvus" --tags "architecture,search" --source agent

# 跳过重复/冲突检测
mnemon remember "原始笔记" --no-diff

# Recall — 意图感知的图增强检索（默认输出为紧凑格式）
mnemon recall "vector database" --limit 10

# 仅发现候选 — 返回短摘要，再按 ID 获取完整内容
mnemon recall "vector database" --brief --excerpt-chars 160
mnemon show <id>

# 输出完整召回结果（signals、meta、时间戳）
mnemon recall "vector database" --verbose

# 显式指定意图覆盖
mnemon recall "为什么选择 Qdrant" --intent WHY

# 按分类/来源过滤
mnemon recall "auth" --cat decision --source agent

# 只在某个 scope 内召回（见下文「用标签限定记忆的适用范围」）
mnemon recall "error responses" --tag scope:project-a

# 简单 SQL LIKE 匹配（更快，无图遍历）
mnemon recall "auth" --basic

# Search — 基于 token 评分的关键词搜索
mnemon search "authentication" --limit 10
mnemon search "authentication" --brief --excerpt-chars 160

# Import — 批量导入 Memory draft（格式与 LLM prompt 见 docs/IMPORT.md）
mnemon import memory_draft.json
mnemon import --dry-run memory_draft.json   # 只验证，不写入
mnemon import --no-diff memory_draft.json   # 跳过去重

# Forget — 软删除洞察
mnemon forget <id>
```

`remember` 和 `import` 仅跳过与活跃记忆逐字节完全相同的内容。不同主体、
变化后的属性值、调整语序的陈述和近似重复内容都会作为新记忆保存。
`remember` 仍会返回建议性的 `diff_suggestion`（`UPDATE`、`CONFLICT` 或
`DUPLICATE`）；实际写入结果以 `action` 的 `added` 或 `skipped` 为准。
完全重复时，兼容字段 `replaced_id` 指向保持不变的已有记忆。
使用 `--no-diff` 则连完全重复的内容也会插入。

如需淘汰已被取代的记忆，先保存新事实，用 `mnemon show <new-id>` 验证，
再显式执行 `mnemon forget <old-id>`。相似度本身不会授权替换；
基于容量的自动清理仍独立生效。
无论哪一种方式移除了 `supersedes` 链中间的记忆，较新的记忆都会直接连到
较旧的记忆，后者仍保持被取代的状态。

**Remember 标志：**

| 标志 | 默认值 | 说明 |
|---|---|---|
| `--cat` | `general` | 分类：`preference`、`decision`、`fact`、`insight`、`context`、`general` |
| `--imp` | `3` | 重要性：1–5 |
| `--tags` | | 逗号分隔的标签 |
| `--entities` | | 逗号分隔的实体（与自动提取合并） |
| `--entity-mode` | `merge` | 实体处理模式：`merge`（传入实体 + 自动抽取）、`provided`（只用 `--entities`）、`auto`（只用自动抽取） |
| `--source` | `user` | 来源：`user`、`agent`、`external` |
| `--no-diff` | `false` | 跳过重复/冲突检测 |
| `--judge` | `false` | 用决策模型 judge 对每个语义候选分类（`judgment.relation`：`duplicate`、`supersedes`、`contradicts`、`related`、`unrelated`）；不会创建任何边。需要 `MNEMON_JUDGE_MODEL` |

**Recall 标志：**

| 标志 | 默认值 | 说明 |
|---|---|---|
| `--limit` | `10` | 最大结果数 |
| `--intent` | (自动检测) | 覆盖意图：`WHY`、`WHEN`、`ENTITY`、`GENERAL` |
| `--cat` | | 按分类过滤 |
| `--source` | | 按来源过滤 |
| `--tag` | | 按完整标签精确过滤（`search` 同样支持） |
| `--basic` | `false` | 使用简单 SQL LIKE 匹配代替智能召回 |
| `--brief` | `false` | 输出仅含短摘要的紧凑 JSON；使用 `mnemon show <id>` 获取选中项全文 |
| `--excerpt-chars` | `240` | 每条 `--brief` 摘要最多包含的 Unicode 字符数 |
| `--judge` | `false` | 用决策模型 judge 为结果打分，添加 `relevance` 字段，并丢弃低于 `--judge-min` 的结果。需要 `MNEMON_JUDGE_MODEL`；judge 缺失或失败时在 stderr 输出警告并返回正常结果 |
| `--judge-min` | `0.5` | 使用 `--judge` 时保留结果所需的最低 judge 相关度（0-1） |
| `--verbose` | `false` | 输出完整召回响应（signals、meta、时间戳） |

`--cat`、`--source` 和 `--tag` 按存储值精确匹配（区分大小写）；`--tag`
必须与某个完整存储标签相等，前缀不算匹配。同时指定多个过滤条件时须全部匹配。
智能召回与 `--basic` 均适用，`search` 的 `--tag` 行为相同。

#### 用标签限定记忆的适用范围

只在某个上下文（项目、仓库或客户）内成立的记忆，可以把适用范围写成标签，
而不必只靠内容本身表达：

```bash
mnemon remember "API error responses use RFC 7807 problem details" \
  --cat decision --imp 5 --tags "scope:project-a" --source agent
mnemon recall "error responses" --tag scope:project-a
mnemon search "error responses" --tag scope:project-a
```

内容里也应保留适用范围，这样不带过滤的召回仍能看出这条事实适用于哪里。
没有该标签的记忆会被 `--tag` 排除，所以真正全局的事实不要打 scope 标签，
召回时也不带过滤。这是在现有标签之上的约定，不是独立的 scope 字段；
一等适用范围元数据的讨论见 #131。

默认紧凑输出针对 LLM/agent 消费优化，包含 `id`、`content`、`category`、
`importance`、`intent`、`matched_via`、`confidence` 和 `score`。使用
`--verbose` 可恢复包含 signals、遍历元数据和时间戳的完整响应。置信度标签只在
紧凑模式输出；完整响应保留原始分数，供调用方自行设置阈值。
对于长记忆，`--brief` 提供更小的发现投影：折叠空白、限制每条摘要长度、输出
无缩进 JSON，并只附带一次 `detail_command` 提示。`search` 同样支持这两个标志。
JSON 继续作为机器可读交换格式，因此既不破坏现有解析器，也无需绑定尚在演进的
序列化草案。

#### Recall 意图检测

自动检测使用本地固定词语模式，无需 LLM 或服务提供商。覆盖英语、普通话
（简体/繁体）、印地语（天城文）、西班牙语、现代标准阿拉伯语、法语、孟加拉语
（孟加拉文）、葡萄牙语、印度尼西亚语（拉丁字母）、俄语（西里尔字母）和德语
的部分疑问句形式；这不代表能理解这些语言的所有表达，也不是跨语言检索准确率承诺。
完整例句及书写变体见[英文说明](../USAGE.md#recall-intent-detection)。

词边界识别 Unicode 字母、组合标记和数字；中文不要求空格。新增语言的模式兼容
Unicode 空白、法语直/弯撇号、西班牙语和葡萄牙语已列词语的组合/分解重音，
以及阿拉伯语常用元音标记和 tatweel。其他方言、阿拉伯字母表现形式和非拉丁
文字的拉丁转写不作系统支持。重音不会被普遍删除。

没有命中时返回 `GENERAL`。新增语言的意图线索互相冲突，或与英/中文线索冲突，
也返回 `GENERAL`；混合语言中一致的线索可正常识别。为保持兼容，仅含英/中文
线索的查询沿用原有计数及 ENTITY 平分规则，例如 `what is the reason` 选择
ENTITY。新增语言忽略成对引号/代码引用中的词语；英/中文引用词沿用原行为。
该规则不理解否定、偶然提及、嵌套引号或复合问题的含义。

宿主 agent 可根据用户含义显式选择意图，同时保留查询和记忆的原语言：

```bash
mnemon recall '¿Por qué elegimos PostgreSQL?' --intent WHY --verbose
mnemon recall 'हमने PostgreSQL कब चुना?' --intent WHEN --verbose
mnemon recall 'Was ist PostgreSQL?' --intent ENTITY --verbose
mnemon recall 'PostgreSQL index tuning' --intent GENERAL --verbose
```

`--intent WHY|WHEN|ENTITY|GENERAL` 与语言无关，优先于自动检测：WHY 为原因、
WHEN 为时间、ENTITY 为是什么/是谁、GENERAL 为中性遍历。意图会影响图遍历
和排序。`--verbose` 输出 `meta.intent` 及 `meta.intent_source`
（`auto` 或 `override`），即使无结果也可查看；`--basic` 完全跳过意图检测。

**Import 标志：**

| 标志 | 默认值 | 说明 |
|---|---|---|
| `--dry-run` | `false` | 只验证 draft 文件，不写入数据库 |
| `--no-diff` | `false` | 跳过去重，将全部洞察作为新记录插入 |

### 图操作

```bash
# Link — 创建类型化边
mnemon link <source_id> <target_id> --type semantic --weight 0.85
mnemon link <source_id> <target_id> --type causal --weight 0.8 \
  --meta '{"sub_type":"causes","reason":"..."}'
mnemon link <new_id> <old_id> --type supersedes --weight 1.0

# Related — 从某个洞察出发的 BFS 遍历
mnemon related <id> --edge causal --depth 2
```

### 生命周期管理

```bash
# GC — 查看低保留度候选
mnemon gc --threshold 0.5 --limit 20

# GC keep — 提升某个洞察的保留度
mnemon gc --keep <id>

# GC compact — 以 VACUUM 重写存储，保持冷启动召回速度
mnemon gc --compact
```

### 记忆体管理

Mnemon 支持命名记忆体（store）进行数据隔离。每个记忆体拥有独立的数据库。

```bash
# 列出所有记忆体（* 标记当前活跃的）
mnemon store list

# 创建新记忆体
mnemon store create work

# 切换默认活跃记忆体
mnemon store set work

# 删除记忆体（不可删除当前活跃的）
mnemon store remove old-project
```

**记忆体解析优先级**（从高到低）：

1. `--store <name>` CLI 标志
2. `MNEMON_STORE` 环境变量
3. `~/.mnemon/active` 文件
4. 回退到 `"default"`

不同 agent 或进程可通过 `MNEMON_STORE` 环境变量使用不同记忆体 — 无全局状态竞争。旧版数据库（`~/.mnemon/mnemon.db`）在首次运行时自动迁移到 `~/.mnemon/data/default/`。

### 可观测性

```bash
mnemon status             # 记忆统计
mnemon log                # 操作日志（默认：最近 20 条）
mnemon log --limit 50     # 显示更多条目
mnemon receipt            # 输出包含近期操作哈希的 JSON 回执
mnemon receipt --limit 50 # 在回执中包含更多操作
```

`mnemon receipt` 是经过隐私缩减的 Memory 边界审计导出，用于共享或归档观察，
而不公开原始记忆、召回查询、路径或操作详情。它输出操作名、时间戳以及标识符和
详情的 SHA-256 哈希，便于团队关联观察到的 `remember`、`recall`、`forget` 或
GC 活动，同时不暴露底层内容；它不是带签名、可由第三方独立验证的 proof。

示例结构：

```json
{
  "schema": "mnemon.memory.receipt.v1",
  "privacy": {
    "raw_detail_included": false,
    "hash_algorithm": "sha256"
  },
  "events": [
    {
      "event_name": "mnemon.memory.operation.observed",
      "operation": "remember",
      "detail_present": true,
      "detail_hash": "..."
    }
  ]
}
```

### 可视化

导出知识图谱进行可视化探索：

```bash
# DOT 格式 — 使用 Graphviz 渲染（brew install graphviz）
mnemon viz --format dot -o graph.dot
dot -Tpng graph.dot -o graph.png

# 交互式 HTML — 直接在浏览器中打开（vis.js，无需安装）
mnemon viz --format html -o graph.html
open graph.html
```

节点按分类着色（decision、fact、insight、preference、context），边按类型着色（temporal、semantic、causal、entity、supersedes）。

---

## 配置

| 变量 | 默认值 | 说明 |
|---|---|---|
| `MNEMON_DATA_DIR` | `~/.mnemon` | 基础数据目录 |
| `MNEMON_STORE` | `default` | 活跃命名记忆体 |
| `MNEMON_EMBED_ENDPOINT` | `http://localhost:11434` | 嵌入 API 端点 |
| `MNEMON_EMBED_MODEL` | `nomic-embed-text` | 嵌入模型 |
| `MNEMON_EMBED_PROTOCOL` | （自动探测） | `ollama` 或 `openai`；以 `/v1` 结尾的端点自动选择 `openai` |
| `MNEMON_EMBED_API_KEY` | （无） | OpenAI 兼容服务器的 Bearer 令牌 |
| `MNEMON_EMBED_KEEP_ALIVE` | 30m | 每次请求后 Ollama 保持嵌入模型加载的时长 |
| `MNEMON_EMBED_DIMENSIONS` | (原生维度) | 嵌入向量维度；可设置截断值（例如 Matryoshka 模型使用 `256`） |
| `MNEMON_JUDGE_MODEL` | （空 = 禁用） | `--judge` 使用的 System One 模型（`clef`、`clef-flash`、`karpo-decision`、`jev-latest` 等） |
| `MNEMON_JUDGE_ENDPOINT` | `http://localhost:11434` | System One 基础 URL，请求发往 `{endpoint}/v1/systemone`；云端端点会收到查询以及被判断记忆的文本 |
| `MNEMON_JUDGE_API_KEY` | （无） | 云端 System One 端点的 Bearer 令牌 |
| `MNEMON_JUDGE_TIMEOUT` | `15s` | 单次判断的总时间预算（Go duration） |
| `MNEMON_EXTRACT_MODEL` | （空 = 禁用） | 抽取模型（如 `clairic`）；`remember` 与 `import` 对未带实体的记忆调用它抽取实体，只保留在记忆中完整出现的名称，并以之取代全大写缩写猜测 |
| `MNEMON_EXTRACT_ENDPOINT` | （无，必填） | 抽取请求 POST 的完整 URL；云端端点会收到这些记忆的全文 |
| `MNEMON_EXTRACT_API_KEY` | （无） | 抽取端点的 Bearer 令牌 |
| `MNEMON_EXTRACT_TIMEOUT` | `15s` | 单次抽取的时间预算（Go duration） |
| `MNEMON_MAX_INSIGHTS` | `1000` | 触发自动清理的活跃洞察数量上限；设为 `0` 可关闭自动清理 |
| `MNEMON_AUTO_PRUNE_MIN_AGE` | `24h` | 可被自动清理前的最短存活时间；支持 `24h`、整数天 `7d`，设为 `0` 可关闭保护期 |

如果所有候选 insight 都仍处于保护期内，活跃数量可暂时高于上限。保护期按本地
实际入库时间计算，因此刚导入的历史记忆也会受到保护。每次删除均为软删除，与
一条 `prune` oplog 记录在同一事务中提交，并通过触发命令的
`auto_pruned_ids` 返回具体 ID，同时保留原有的 `auto_pruned` 计数。

---

## 嵌入向量支持（可选）

Mnemon 无需嵌入服务即可完整运行 — 所有核心功能（remember、recall、link、图遍历）开箱即用。配置 Ollama 或 OpenAI 兼容服务器可通过向量相似度增强召回精度，但从不是必需的。

### 有无嵌入的对比

| 能力 | 无嵌入向量 | 有嵌入向量 |
|---|---|---|
| **召回锚点** | 关键词 + 时间 | 关键词 + 向量 + 时间（RRF 混合） |
| **语义边** | Token 重叠（较粗） | 余弦相似度 ≥ 0.50（精确） |
| **遍历评分** | 纯结构分 | 结构 + 语义 |
| **重排序权重** | 关键词 45%、实体 25%、图 30% | 关键词 30%、实体 15%、相似度 35%、图 20% |

配置的嵌入服务不可用时，重排序系统会自动将相似度权重重新分配给关键词和图信号 — 无需额外配置或降级模式标志。Mnemon 在运行时以 2 秒超时检测服务可用性。

如果服务有响应，但查询嵌入生成失败（例如所选模型不存在），`recall` 会向 stderr
输出一行警告，并继续使用不含向量相似度的检索。JSON 结果仍输出到 stdout。

### 安装

Ollama 仍是默认服务：

```bash
brew install ollama              # 或参见 https://ollama.ai
ollama pull nomic-embed-text     # 下载嵌入模型
```

使用 OpenAI 兼容服务器时，将端点指向其 `/v1` 基础 URL，并选择服务器上的嵌入模型。无需认证的本地服务器可省略 API key：

```bash
export MNEMON_EMBED_ENDPOINT=http://127.0.0.1:18000/v1
export MNEMON_EMBED_MODEL=bge-m3-mlx-8bit
export MNEMON_EMBED_API_KEY=sk-... # 无需认证的本地服务器可省略
```

仅当兼容端点不以 `/v1` 结尾时，才需要显式设置 `MNEMON_EMBED_PROTOCOL=openai`。

验证：

```bash
mnemon embed --status
```

`embedding_available` 会使用一段简短的合成文本，验证当前配置的模型能否返回非空
向量，采用正常嵌入请求的 30 秒超时。这个显式诊断可能加载模型，也可能产生服务商
请求费用，但不会发送已保存的记忆。旧字段 `ollama_available` 对两种协议均保留
服务可用性的含义，因此它可能为 `true`，而 `embedding_available` 为 `false`。
覆盖率统计已存储的向量，不能证明当前模型仍能生成新向量。

```json
{
  "total_insights": 87,
  "embedded": 87,
  "coverage": "100%",
  "embedding_available": true,
  "ollama_available": true,
  "protocol": "ollama",
  "model": "nomic-embed-text"
}
```

为兼容现有脚本，`ollama_available` 字段会继续保留；新集成应使用
`embedding_available` 和 `protocol`。

### 根据先例筛选召回的 ID（实验性）

例如，这次任务用上了本产品的发布清单，却主动跳过了另一款产品的类似清单。
把这两条记录的完整 ID 和 `recall --brief` 返回的新候选 ID 交给 `triage`：

```bash
mnemon triage --used "$useful" --skipped "$irrelevant" "$first" "$second"
```

两个选项都可以重复指定，先例合计最多 128 条，候选最多 128 条。所有 ID 必须
互不重复，来自同一记忆体，且使用相同的嵌入模型和设置。系统能检查维度是否一致，
但不会逐条记录模型身份。这一步无需连接嵌入服务。

`results` 按候选顺序返回。每个 `id` 的 `decision` 为 `include`（更接近采用的先例）、
`skip`（更接近跳过的先例）或 `abstain`（暂不判断，并给出 `reason`）。向量可比时，
`used` 和 `skipped` 各列出最近先例的 `id` 和余弦相似度 `similarity`，这不是概率。
胜方必须达到 `--min-similarity`（默认 0.85），且领先至少 `--min-margin`（默认 0.05）。
平局永远不判断。请根据自己的先例调整这两个经验值。

找不到、已删除、已被取代或向量不可用的候选会得到 `abstain`，留给调用方判断。
先例不可用则整个请求失败，以免遗漏一方的证据。标签只在本次调用生效；
此命令不增加访问次数、不改变排序，也不会把召回命中当作采用记录。

### 回填已有洞察

如果在使用 mnemon 之后才配置嵌入服务，已有洞察不会有嵌入向量。一条命令即可回填：

```bash
mnemon embed --all
```

这会为所有未嵌入的洞察生成嵌入向量并自动创建语义边。可在前后使用 `mnemon embed --status` 检查覆盖率。

---

## 架构

```
┌──────────────────┐     CLI commands      ┌──────────────────┐
│   LLM Agent      │ ───────────────────── │     Mnemon       │
│ (Claude Code,    │  remember, recall,    │                  │
│  Cursor, etc.)   │  link, forget, gc     │  SQLite (WAL)    │
└──────────────────┘                       │  ┌────────────┐  │
                                           │  │ Insights   │  │
        The LLM decides WHAT               │  ├────────────┤  │
        to remember and link.              │  │ 4 Edge     │  │
                                           │  │ Types:     │  │
        Mnemon handles HOW                 │  │ temporal   │  │
        to store, index, and               │  │ entity     │  │
        retrieve.                          │  │ causal     │  │
                                           │  │ semantic   │  │
      ┌──────────────────┐                 │  ├────────────┤  │
      │ Embedding server │  (optional)     │  │ Embeddings │  │
      │ configured model │ ◄───────────── │  └────────────┘  │
      └──────────────────┘                 └──────────────────┘
```

受 [MAGMA](https://arxiv.org/abs/2601.03236) 四图模型启发。详见[设计与架构](DESIGN.md)。
