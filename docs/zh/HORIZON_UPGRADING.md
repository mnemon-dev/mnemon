# Mnemon Horizon 存储升级与回滚

[English](../HORIZON_UPGRADING.md) · **中文**

Horizon 将每个租户的数据存放在 `<data-root>/users/<userKey>/` 下。新建的单库使用 `horizon.db`。旧版分库使用 `records.db`、`memory-index.db`（或 `memory-agent.db`）和 `memory-views.db`。模型预算账本单独存储，升级前请检查配置中的 `budgetFile` 和数据根目录下的默认文件 `model-budget.db`。

## 升级准备

1. 停止服务与本地写入进程。保留当前二进制文件和配置。
2. 完整备份数据根目录，包括清单及 SQLite 附属文件。同时保留 CLI 状态目录和单独配置的账本，妥善保管凭证。
3. 使用备份副本测试新版本。传入包含 `users/` 的根目录绝对路径。核对来源数量，抽查记录及其引文，确认无误后再切换正式服务。

## 离线校验与迁移

```bash
mnemon-horizon storage verify --data-dir /absolute/path/to/copy
# 仅在需要将旧分库迁移到统一存储时执行
mnemon-horizon storage migrate --data-dir /absolute/path/to/copy
mnemon-horizon storage verify --data-dir /absolute/path/to/copy
```

以上操作不调用模型。仅在需要将旧分库迁移到统一存储时执行 `storage migrate`。`serve --mode full` 和 `serve --mode lite` 共用同一种存储布局。切换运行方式前先停止当前进程。

## 补齐待整理会话的位置

旧消息写入时可能尚未获得会话位置。在消息仍待整理时，使用原来的来源 ID、记录 ID、角色和逐字相同的正文，补上来自原始会话的位置，并分配新的操作 ID。可直接参考 [HTTP 接口示例](horizon-v1-abi.md)中的记录和维护请求。

补录会保留记录代次、分块 ID 与原文。下次执行版本检查前，请先从回执获取新版本。重复提交相同位置不会产生额外变更。若已有位置不同、记录已经整理或版本校验失败，请先核对冲突原因。请勿用导入时间推断会话顺序。

## 回滚

停止全部写入进程，单独保留升级后的目录。将升级前核验过的快照恢复到新目录，使用旧二进制文件和配套配置启动服务。恢复写入前，核对快照之后的操作和预算消耗。CLI 仅提供 `storage verify` 和 `storage migrate` 两个存储命令，回滚需要使用升级前的备份。
