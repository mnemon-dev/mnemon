# Mnemon 1.x 兼容性

[English](../COMPATIBILITY.md) · **中文**

Mnemon 1.0.0 确立了以下公共接口。1.x 版本会保持文档中已有调用方式和返回字段含义的兼容性。后续版本可能增加命令、选项和返回字段。客户端应按字段名读取，并允许出现额外字段。

| 组件 | 保持兼容的范围 |
|---|---|
| Memory | 已公开的 `mnemon` 命令、参数和 JSON 字段。现有用户可以沿用 `mnemon.db`、记忆库和钩子。 |
| [Index](index-README.md) | `mnemon-index` 命令行接口、`sessions` 和 `messages` 等公开只读 SQL 视图，以及通过 `message_uid` 和 `resolve` 回读并校验原文的协议。 |
| [Horizon](horizon-README.md) | `mnemon-horizon` 命令行接口和文档列出的 [HTTP v1 接口](horizon-v1-abi.md)，包括操作回执、版本检查和原文引用。 |
| Go | `github.com/mnemon-dev/mnemon/pkg/index` 和 `github.com/mnemon-dev/mnemon/pkg/sessioninput` 两个包的公开 API。 |

## 从 0.2.17 更新

沿用原安装渠道更新 Memory 即可。通过 npm 安装的用户可以运行 `mnemon update`。现有数据无需转换。Index 和 Horizon 可按需单独安装，分别使用独立的 `index.db` 和 `horizon.db`。

**1.0.0 的不兼容变更** — 已移除预览命令 `mnemon agency`、`mnemon memory-agent`（含 `aml-*`）、`mnemon records` 和 `mnemon serve`。如果脚本调用了这些命令，请在更新前检查。

## 可能变化的部分

检索顺序、排序分数、模型选择和生成文本可能变化。原文校验依赖源内容仍然可用。保存 Index 引用时，请保留内容哈希，并在回读时检查校验状态。

请通过公开接口访问存储。内部 SQLite 表结构和索引可能调整。未来若需要迁移存储格式，相应版本会提供升级路径。已经部署 Horizon 的用户可参阅 [Horizon 存储与回滚](HORIZON_UPGRADING.md)。
