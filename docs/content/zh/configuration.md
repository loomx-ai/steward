---
title: "配置参考"
description: "监听地址、数据库、登录方式、角色、扫描并发、定时扫描、OIDC 和版本检查相关的环境变量及默认值。"
navTitle: "配置参考"
---

Steward 通过环境变量配置。`steward server start` 也以命令行参数的形式支持其中最常用的几项，运行 `steward server start --help` 可查看完整列表。

## 服务配置

| 变量 | 用途 | 默认值 |
| --- | --- | --- |
| `STEWARD_ADDR` | 监听地址 | `127.0.0.1:8585` |
| `STEWARD_HOME` | 数据目录，存放 SQLite 数据库、凭证密钥和服务状态文件 | `~/.steward` |
| `STEWARD_AUTH_MODE` | `local`（无需登录，仅限本机访问）或 `token` | `local`；设置了令牌时为 `token` |
| `STEWARD_AUTH_TOKEN` | Token 模式的登录令牌 | — |
| `STEWARD_AUTH_ROLE` | 令牌对应的角色：`viewer`、`operator` 或 `admin` | `admin` |
| `STEWARD_AUTH_SUBJECT` | 使用令牌执行操作时，审计记录中显示的操作者名称 | `local-admin` |
| `STEWARD_CREDENTIAL_MASTER_KEY` | 32 字节密钥的 Base64 编码，用于加密已保存的云凭证。本机模式配合 SQLite 时会在数据目录自动生成 `credential-master-key`；Token 模式和 PostgreSQL 必须设置此变量。只要数据还在，就必须一直保留这个密钥。 | — |
| `STEWARD_DB_DRIVER` | `sqlite` 或 `postgres` | `sqlite` |
| `STEWARD_DB_DSN` | SQLite 文件路径或 PostgreSQL 连接串 | 数据目录中的 `steward.db` |
| `STEWARD_DB_MAX_CONNS` | PostgreSQL 连接池上限，正整数。应低于数据库角色的连接数限制。 | 20 |
| `STEWARD_SCAN_CONCURRENCY` | 同时执行的扫描项数量，正整数 | `4` |
| `STEWARD_PUBLIC_URL` | 访问 Steward 的地址，例如 `https://steward.example.com`。设置后，[失败通知](./schedules.md#notifications)中会附带扫描详情链接 | — |

[OIDC 云连接](./oidc.md)使用 `STEWARD_OIDC_ISSUER_URL`、`STEWARD_OIDC_WORKSPACE_ID` 和 `STEWARD_OIDC_SIGNING_KEY_FILE`。

当 `LC_ALL`、`LC_MESSAGES` 或 `LANG` 为中文语言环境时，命令行显示中文，否则显示英文。

<span id="roles"></span>

## 角色

| 角色 | 权限 |
| --- | --- |
| `viewer` | 查看云连接、扫描、资源清单、资源关系、清理任务和审计记录 |
| `operator` | 在 viewer 基础上，可以发起和控制扫描、管理定时扫描、标记资源，以及创建、执行、暂停和恢复清理任务 |
| `admin` | 在 operator 基础上，可以添加、重命名、验证、替换凭证和删除云连接，以及修改定时扫描的全局设置和通知渠道 |

本机模式下始终是 admin。

<span id="schedules"></span>

## 定时扫描

[定时扫描](./schedules.md)由服务进程自行调度，不需要额外配置：

- 两次运行至少间隔 1 小时；Steward Cloud 上至少间隔 6 小时。
- 使用 PostgreSQL 运行多个 Steward 实例时，同一个计划时间点只会由一个实例发起扫描。
- 通知渠道的 Webhook 地址可以是内网地址；Steward Cloud 上只能发送到公网地址。

## 版本检查

Steward 会向 `checkpoint.loomx.ai` 询问是否有新版本，以及当前版本是否受安全公告影响。`steward version` 会显示结果，任何命令都会显示适用的安全公告，常驻服务每天再检查一次。

检查请求只传当前版本号。Steward 保留已有的 `checkpoint_signature` 文件，不再读取或发送旧签名。结果缓存在 `checkpoint_cache` 中，24 小时后或版本变更时失效。请求默认 3 秒超时，检查失败不影响命令执行。

| 变量 | 用途 | 默认值 |
| --- | --- | --- |
| `STEWARD_CHECKPOINT_DISABLE` | 非空且不为 `0` 时，关闭版本检查和统计 | — |
| `DO_NOT_TRACK` | 同上 | — |
| `STEWARD_CHECKPOINT_SIGNATURE_DISABLE` | 暂停统计，保留版本检查 | — |
| `STEWARD_TELEMETRY_DISABLE` | 同上 | — |
| `STEWARD_CHECKPOINT_URL` | 检查服务地址 | `https://checkpoint.loomx.ai` |
| `STEWARD_CHECKPOINT_TIMEOUT` | 请求超时，Go duration 格式 | `3s` |

持续集成环境会同时关闭检查和统计。Steward 识别 `CI`、`TF_BUILD`、`JENKINS_URL`、`TEAMCITY_VERSION` 和 `CODEBUILD_BUILD_ID`，忽略空值、`0` 和 `false`。

`steward update` 直接从 GitHub Releases 下载，关闭检查后仍可正常升级。

## 安装统计

官方稳定版默认开启基础统计。如希望从首次启动前就关闭，可为服务和命令行都设置 `STEWARD_TELEMETRY_DISABLE=1`。环境变量只暂停当前进程的采集和发送，不改变保存的选择。自定义版本检查服务也会暂停统计。普通源码构建、预览版和 Steward Cloud 服务不参与统计。

Steward 通过 HTTPS 向美国区 PostHog 的 `us.i.posthog.com` 发送新生成的随机安装标识、版本、操作系统、架构、事件编号和时间。每个数据目录使用独立标识，多人共用一台服务只计一个安装。运行命令或常驻服务每天签入时，按 UTC 日和版本去重。项目已设置丢弃客户端 IP，关闭地理位置推断和人物画像。正式项目当前的事件保留期为两年。

管理员可在 **设置 → 常规 → 隐私** 关闭「分享安装统计」。选择对同一数据目录下的命令和服务生效，重启后保留。关闭会清空本地统计队列和标识，重新开启会生成新标识。已经发出的事件无法通过开关撤回。离线事件暂存在 `statistics/production/usage.sqlite`，最多从生成时起补报 24 小时，发送器运行时清除过期记录。

「同时分享功能使用情况」默认关闭。开启后，按日记录服务器处理过的功能类别及接口结果，包括成功、请求被拒和服务错误。扫描或清理请求被接受时，任务仍可能尚未完成。关闭该选项会清除待发的功能事件。统计不包含命令、请求原文、账号、凭据、云连接详情、资源清单、资源标识、扫描结果或审计内容。

[网络访问与登录 →](./deployment.md#network)
