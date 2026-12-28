# Mnemon Horizon（`mnemon-horizon`）

[English](../horizon-README.md) · **中文**

Horizon 将带版本的来源记录及其分块保存在 SQLite（`horizon.db`）中。事件、事实、指令、脉络和 View 都能追溯到原文证据。可从 `mnemon-horizon_<version>_<os>_<arch>` 发行包或 Homebrew 的 `mnemon-dev/tap/mnemon-horizon` 安装。

运行 `mnemon-horizon --version` 查看已安装的版本。命令行接口和 HTTP API 的兼容范围见 [1.x 兼容性](COMPATIBILITY.md)。

## 在本机快速上手

进入 `mnemon-horizon` 所在目录，在 Bash 中运行下列命令。示例使用临时主目录和空白环境，无需启动服务或配置模型，也不会发起模型调用。

<!-- test:quickstart -->
```bash
root="$(mktemp -d)"
horizon_demo() {
  env -i PATH="$PATH" HOME="$root" ./mnemon-horizon "$@" \
    --local --data-root "$root/data" --state-dir "$root/state" --user-id demo
}

horizon_demo write "All tenant state lives in unified horizon.db under WAL mode." \
  --source project-notes --id adr-001 --role document \
  --locator file:adr-001 --title "SQLite WAL Mode"
horizon_demo search "unified horizon.db WAL" --source project-notes
horizon_demo op last
```

写入命令返回记录 `adr-001` 及分块引用。检索命令返回原句和引文。最后一条命令返回最近一次检索的操作回执，`opId` 应与检索结果一致，状态应为 `succeeded`。

词法检索支持孟加拉文、天城文及其元音符号，也可以与英文、汉字混合查询。首次以可写方式打开 1.0.0 数据库时，Horizon 会重置检索索引并分批重建。索引尚未就绪时，检索可在内存中读取原始记录。只读访问不会修改数据库。记录版本和引文保持不变。

## 文件与批量写入

在同一个终端中继续操作。下面演示如何写入单个文档，以及从标准输入批量读取记录。每条记录独占一行，同一来源内的记录 ID 应保持稳定。

<!-- test:quickstart -->
```bash
printf '%s\n' '# Release policy' 'Keep one receipt per operation.' > "$root/policy.md"
horizon_demo write --source project-notes --role document --id policy --file "$root/policy.md"
horizon_demo write --source discussion --jsonl - <<'JSONL'
{"id":"m1","role":"user","content":"Which database?","position":{"session":"sample","ordinal":1}}
{"id":"m2","role":"assistant","content":"SQLite.","position":{"session":"sample","ordinal":2}}
JSONL
```

`mnemon-index export` 输出会话对象组成的 JSON 数组。使用 `--jsonl` 前，需要先把每条消息转换为独立记录。详见[会话导入指南](horizon-session-import.md)。

## 启动 HTTP 服务

以下命令在新的临时目录中启动一个独立的本地服务。请妥善保管生成的所有者密钥。远程 CLI 使用 `--url http://127.0.0.1:8090` 和相同的 `HORIZON_API_KEY` 环境变量连接服务。

```bash
export HORIZON_API_KEY="$(./mnemon-horizon admin token)"
./mnemon-horizon serve --listen 127.0.0.1:8090 --data-root "$(mktemp -d)" \
  --auth-key-env HORIZON_API_KEY --consolidate off
```

如需内置自动整理，请先配置模型，再启动相应的自动整理模式。`--local` 选择在进程内直接执行。即使采用本地模式，已有的模型配置和环境变量仍可能触发模型调用。

权限说明见 [v1 HTTP 与 CLI 接口](horizon-v1-abi.md)。存储校验、迁移及回滚步骤见[升级指南](HORIZON_UPGRADING.md)。

## 许可证

使用 Apache-2.0 许可证（`LICENSE`）。第三方声明见 `LICENSE.v8` 和 `LICENSE.memory-agent`。
