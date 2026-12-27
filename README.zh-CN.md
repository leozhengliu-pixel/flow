<div align="center">

# Flow

**面向规划、任务管理与团队协作的自托管工作空间。**

[![CI](https://github.com/leozhengliu-pixel/flow/actions/workflows/ci.yml/badge.svg)](https://github.com/leozhengliu-pixel/flow/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

[English](README.md) | [简体中文](README.zh-CN.md)

</div>

Flow 将任务、项目、周期、计划、文档、客户请求与工作区管理集中在一个专注的应用中。项目由 React Web 客户端与 Go API 组成，默认使用 SQLite 和本地文件，也可配置 PostgreSQL、MySQL、标准 S3/MinIO 与 Redis 协调层。

> [!IMPORTANT]
> Flow 仍处于活跃开发阶段。将实例暴露到互联网之前，请审查安全配置并替换全部开发凭据。

## 核心能力

- **任务工作流**：创建、编辑、归档、关联、订阅、评论、附件和批量修改。
- **规划管理**：项目、项目更新、里程碑、计划、周期、保存视图与团队工作流。
- **团队协作**：活动时间线、通知、在线状态、全文搜索、草稿和富文本文档。
- **工作区管理**：账户生命周期、邀请、角色、团队、标签、模板、导入与导出。
- **客户上下文**：客户、需求、发布、请求审批、订阅与 SLA 规则。
- **国际化**：支持英文和简体中文，并持久化语言偏好。

## 快速开始

### 环境要求

- Go `1.26.12`，见 [`api/go.mod`](api/go.mod)
- Node.js `24.19+` LTS（生产基线声明在 [`.nvmrc`](.nvmrc)）
- npm `10.9.2`

CI 还会在 Node.js 26 上执行完整的 Web 验证，作为前向兼容检查。在新版本进入 LTS 并经过明确升级前，Node.js 24 仍是受支持的生产基线。

### 启动 API

```bash
git clone https://github.com/leozhengliu-pixel/flow.git
cd flow/api
go run ./cmd/server
```

API 默认监听 `http://127.0.0.1:8080`，健康检查地址为 `http://127.0.0.1:8080/api/health`。

### 启动 Web

在另一个终端中执行：

```bash
cd flow/web
npm ci
npm run dev
```

打开 `http://127.0.0.1:5173`。

### Docker

本地 Docker 启动时，先生成前端与 API 产物，再启动单容器 Compose 服务：

```bash
./scripts/build-local-docker-assets.sh
docker compose up -d --build
```

打开 `http://127.0.0.1:5173`。API 健康检查也暴露在
`http://127.0.0.1:8080/api/health`。

首次部署不会创建演示工作区。注册或登录后会进入创建工作区流程。

## 升级

升级现有部署前，请按[升级指南](docs/bounded-metadata-activation.md#upgrade-from-an-earlier-version)安排停机。
先让所有 Agent 工作进程完成手头的任务并退出，再停止全部服务器和其他写入进程，一起备份数据库和文件。
先启动一台新服务器，等 `/api/health` 返回 200 并核对数据后，再启动其余服务器和配套版本的工作进程。
回滚时需恢复升级前的整套备份。

## 常用配置

较新的设置只能在 YAML 配置文件（`FLOW_CONFIG_FILE`）中设置，例如上传大小上限（配置文件中的
`server.storage.uploadMaxBytes`，默认 100 MiB），详见 [部署配置](docs/configuration.md)。

| 环境变量 | 默认值 | 用途 |
| --- | --- | --- |
| `FLOW_DATABASE_DRIVER` | `sqlite` | `sqlite`、`postgres` 或 `mysql`。 |
| `FLOW_DATABASE_PATH` | `data/flow.db` | SQLite 数据库路径。 |
| `FLOW_DATABASE_URL` | 未设置 | PostgreSQL/MySQL 连接 URL。 |
| `FLOW_WORKSPACE_STATE_MAX_BYTES` | `67108864` | 工作区根记录序列化后的字节上限。单独存储的记录不计入此大小。 |
| `FLOW_REDIS_MODE` | `disabled` | `disabled`、`standalone` 或 `cluster`；启用时必须使用 PostgreSQL/MySQL。启用后同时用于集群协调和热缓存（issue 详情/列表、项目目录、workspace metadata）。 |
| `FLOW_REDIS_URL` | 未设置 | Redis 连接 URL；也可使用 `FLOW_REDIS_ADDRS`。 |
| `FLOW_STORAGE_DRIVER` | `local` | `local` 或 `s3`。 |
| `FLOW_STORAGE_LOCAL_PATH` | `data/uploads` | 本地附件存储目录。 |
| `FLOW_APP_URL` | `http://localhost:5173`（镜像默认为 `http://127.0.0.1:5173`） | 账户邮件中使用的 Web 地址。 |
| `FLOW_SMTP_HOST` | 未设置 | SMTP 主机。 |
| `FLOW_SMTP_PORT` | `587` | SMTP 端口。 |
| `FLOW_SMTP_USERNAME` | 未设置 | SMTP 用户名。 |
| `FLOW_SMTP_PASSWORD` | 未设置 | SMTP 密码。 |
| `FLOW_SMTP_FROM` | 未设置 | 账户邮件发件地址。 |
| `FLOW_COOKIE_SECURE` | `false` | 强制使用安全 Cookie，生产环境应启用。 |
| `FLOW_DEV_AUTH_TOKENS` | `false` | 在开发响应中返回账户操作令牌，仅可在隔离的本地开发环境中开启。 |
| `FLOW_TRUST_PROXY_HEADERS` | `false` | 信任受控反向代理传入的转发信息。 |
| `FLOW_AGENT_ENABLED` | `false` | 启用 Flow Agent 与 AI Pulse 摘要（提供方变量见 `docs/configuration.md`）。 |
| `FLOW_TTS_ENABLED` | `false` | 为 Pulse 摘要启用“收听”（文字转语音）。 |
| `FLOW_TTS_BASE_URL` | `FLOW_AGENT_BASE_URL` | 提供 `/audio/speech` 的 OpenAI 兼容 API 地址。 |
| `FLOW_TTS_API_KEY` | `FLOW_AGENT_API_KEY`（仅当 `FLOW_TTS_BASE_URL` 与 `FLOW_AGENT_BASE_URL` 相同） | 语音接口凭据；支持 `_FILE`。语音服务不是 Agent 提供方时必填，否则启动时警告并关闭“收听”。 |
| `FLOW_TTS_MODEL` | `gpt-4o-mini-tts` | 语音模型。 |
| `FLOW_TTS_VOICE` | `alloy` | 语音音色。 |

仅当可信代理会覆盖客户端传入的转发请求头时，才启用 `FLOW_TRUST_PROXY_HEADERS`。

PostgreSQL/MySQL、S3/MinIO、Google OAuth、企业 OIDC、SAML、Secret 文件和
OpenTelemetry 的完整配置见 [部署配置](docs/configuration.md) 与 [`.env.example`](.env.example)。

## 开发应用

应用接入、OAuth 安装、客户端凭据、权限范围和外部 Agent 开发，见
[Flow 开发者指南](docs/developers.zh-CN.md)（[English](docs/developers.md)）。

## 验证

```bash
cd web
npm ci
npm run lint
npm run build

cd ../api
go test ./...
```

默认 Web Job 使用 Node.js 24 LTS；独立且必须通过的兼容性 Job 会在 Node.js 26 上重复安装、lint 与构建。

## 参与项目

- 提交改动前请阅读[贡献指南](CONTRIBUTING.md)。
- 所有项目空间均遵循[行为准则](CODE_OF_CONDUCT.md)。
- 可复现的问题与范围明确的功能建议请提交到 [GitHub Issues](https://github.com/leozhengliu-pixel/flow/issues)。
- 安全漏洞请按[安全策略](SECURITY.md)私密报告，不要创建公开 Issue。
- 使用与排错方式见[支持说明](SUPPORT.md)。

## 许可证

Flow 使用 [Apache License 2.0](LICENSE) 发布。署名信息见 [NOTICE](NOTICE)。
