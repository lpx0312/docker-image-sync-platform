# CLAUDE.md

本文件为在本仓库中协作开发时向 Claude Code（claude.ai/code）提供的指引。

## 项目概览

本项目为 Docker 镜像同步平台：后端 Go、前端 Vue.js，通过 GitHub Actions 工作流，将 Docker Hub、GCR 等来源的镜像自动同步到阿里云容器镜像服务（ACR）。

## 架构概览

### 后端（Go）
- **框架**：Gin（REST API）
- **数据库**：MySQL，ORM 为 GORM
- **配置**：Viper
- **日志**：Zap 结构化日志
- **Git**：go-git，带缓存优化
- **镜像仓库**：go-containerregistry

### 前端（Vue.js）
- **框架**：Vue 3（Composition API）
- **UI**：Element Plus
- **状态**：Pinia
- **路由**：Vue Router
- **构建**：Vite
- **HTTP**：Axios

### 目录结构
```
docker-image-sync-platform/
├── main.go                    # 应用入口
├── config.yaml               # 配置文件
├── Makefile                  # 构建与开发命令
├── internal/                 # 后端内部包
│   ├── config/              # 配置管理
│   ├── database/            # 数据库连接与迁移
│   ├── handlers/            # HTTP 处理器
│   ├── middleware/          # 中间件（CORS、日志、限流等）
│   ├── models/              # 数据模型
│   ├── services/            # 业务逻辑
│   └── logger/              # 日志工具
├── docs/                     # API 文档
│   ├── swagger.json         # OpenAPI 2.0 规范文件
│   ├── swagger-ui.html      # Swagger UI 界面
│   └── SWAGGER使用说明.md    # 文档使用指南
├── web/                     # 前端 Vue 应用
│   ├── src/
│   │   ├── api/            # API 封装
│   │   ├── components/     # 组件
│   │   ├── router/         # 路由
│   │   ├── stores/         # Pinia
│   │   └── views/          # 页面
│   └── package.json
├── deploy/                  # Docker 部署相关
│   ├── docker-signal/      # 前后端分离部署
│   └── docker-all/         # 前后端一体部署
├── scripts/                 # 脚本
└── logs/                    # 应用日志（运行时生成）
```

## 核心服务

### 1. Git 服务工厂
- `internal/services/git_factory.go`
- 动态创建 Gitee/GitHub 的 Git 服务实例
- 负责克隆仓库与解析镜像清单文件

### 2. GitHub 服务
- `internal/services/github.go`
- 监控 GitHub Actions 工作流
- 查询运行状态与日志

### 3. 配置服务
- `internal/services/config.go`
- 加密存储配置
- 对系统设置做数据库 CRUD

### 4. 同步处理器
- `internal/handlers/sync.go`
- 处理镜像同步请求
- 支持单条与批量同步

### 5. Git 优化服务
- `internal/services/git_optimized.go`
- 带缓存与稀疏检出的 Git 操作
- 含 GitHub 代码操作测试：`PullImagesFileForTesting()`、`UpdateImagesFileForTesting()`

## API 结构

### 基础路径：`/api/v1`

### Swagger API 文档
- **Swagger UI**：`http://localhost:8080/api/v1/docs.html`
- **OpenAPI JSON**：`http://localhost:8080/api/v1/swagger.json`
- **静态资源目录**：`http://localhost:8080/api/v1/docs/`
- **使用说明**：`docs/SWAGGER使用说明.md`

### 同步 (Sync)
- `POST /sync/submit` — 提交单镜像同步
- `POST /sync/batch` — 批量同步
- `POST /sync/batch/mock` — 模拟批量同步（测试用）
- `GET /sync/status/:taskId` — 查询单个任务状态
- `GET /sync/batch/status/:taskId` — 查询批量任务状态
- `GET /sync/history` — 同步历史

### 镜像管理 (Images)
- `GET /images/list` — 分页列表（支持搜索、状态与架构筛选）
- `GET /images/stats` — 各状态数量统计
- `GET /images/:id` — 详情
- `DELETE /images/:id` — 删除记录（软删除）
- `POST /images/:id/retry` — 失败重试
- `POST /images/:id/check` — 检查单个镜像是否存在于 ACR
- `POST /images/batch-check` — 批量检查镜像是否存在于 ACR

### 配置 (Config)
- `GET /config/status` — 配置状态（不含敏感信息）
- `GET /config/all` — 全部配置
- `GET /config/debug/:key` — 调试：获取指定配置项
- `GET /config/git-repository` — 获取当前 Git 仓库类型
- `PUT /config/git-repository` — 切换 Git 仓库类型（gitee/github）
- `GET /config/git` — Git 详细配置
- `PUT /config/git/gitee` — 更新 Gitee
- `PUT /config/git/github` — 更新 GitHub
- `POST /config/git/test` — 测试 Git 连接
- `POST /config/git-test-operations` — 测试 GitHub 拉取与提交（三步完整测试）
- `GET /config/git-optimization` — 获取 Git 优化配置
- `PUT /config/git-optimization` — 更新 Git 优化配置
- `GET /config/git-performance` — Git 性能指标
- `GET /config/git-network-test` — Git 网络质量测试
- `GET /config/aliyun-db` — 获取阿里云 ACR 配置
- `PUT /config/aliyun-db` — 更新阿里云 ACR 配置
- `POST /config/aliyun/test` — 测试阿里云 ACR 连接

### GitHub
- `GET /github/runs` — 工作流运行列表
- `GET /github/runs/:runId` — 运行详情
- `GET /github/rate-limit` — API 速率限制

### 健康检查
- `GET /health` — 系统健康检查

## 配置

### 主配置文件：`config.yaml`
主要段落：
- `server`：HTTP 服务
- `database`：MySQL
- `git`：Gitee/GitHub 仓库及优化参数（操作模式、稀疏检出、缓存等）
- `aliyun`：阿里云镜像仓库
- `log`：日志
- `sync`：同步任务（超时、并发、重试等）
- `github_actions`：工作流文件名和状态检查间隔
- `security`：限流与 CORS

### 安全说明
- 敏感信息（密码、Token）在库中加密存储
- API 限流
- CORS 与前端访问控制
- 请求日志与错误处理中间件

## 数据库模型

### 核心表
- `image_sync_records`：单条镜像同步记录
- `sync_tasks`：批量任务
- `system_configs`：加密配置

### 关键字段
- 同步状态（pending、running、success、failed、retrying、skipped）
- 与 GitHub Actions 的关联
- 多架构（amd64、arm64）
- 重试与优先级

## 前端主要页面与组件

### 页面
- `SyncView.vue` — 镜像同步
- `ImagesView.vue` — 镜像管理与状态
- `ConfigView.vue` — 系统配置
- `GitHubView.vue` — 工作流监控

### 重要组件
- `SingleSyncForm.vue` — 单镜像同步
- `BatchSyncForm.vue` — 批量同步
- `GitConfigForm.vue` — Git 配置与 GitHub 测试入口
- `GitTestResultDialog.vue` — 测试结果展示
- `AliyunConfigForm.vue` — ACR 配置

## GitHub 代码操作测试功能

### 说明
在正式用于镜像同步前，可通过该功能校验 GitHub 配置是否可用。

### 能力
- **三步流程**：从仓库拉取 `images.txt` → 写入测试内容并提交 → 推送并校验
- **耗时**：记录 pull、commit、push 各步耗时
- **错误信息**：便于排查
- **界面**：Vue 弹窗分步展示结果

### 接口
- **URL**：`POST /api/v1/config/git-test-operations`
- **请求体示例**：
  ```json
  {
    "repo_url": "https://github.com/username/repository.git",
    "username": "github-username",
    "token": "github-personal-access-token",
    "email": "user@example.com",
    "branch": "main"
  }
  ```
- **响应示例**：
  ```json
  {
    "success": true,
    "message": "GitHub代码操作测试部分失败",
    "data": {
      "pull_success": false,
      "pull_time": 21070,
      "commit_success": false,
      "commit_time": 0,
      "push_success": false,
      "push_time": 0,
      "test_images_txt": false,
      "total_time": 21071,
      "commit_sha": "",
      "error_message": "Detailed error information..."
    }
  }
  ```

### 前端
- **GitConfigForm.vue**：GitHub 配置区含「测试代码拉取和提交」按钮
- **GitTestResultDialog.vue**：整体状态、各步耗时、错误与排查提示、成功时的 commit SHA 与 GitHub 链接、表格统计等

### 实现要点
- **后端**：测试目录如 `/tmp/git-test-operations`
- **Git**：真实 clone、commit、push
- **错误处理**：尽量给出可读说明
- **安全**：隔离临时环境，不影响生产数据

### 使用步骤
1. 打开 Web 端「配置」页
2. 填写 GitHub 仓库 URL、用户名、Token、邮箱、分支等
3. 在 GitHub 配置区点击「测试代码拉取和提交」
4. 在弹窗中查看各步结果
5. 全部通过后再用于实际同步

## 本地开发测试方法

### 开发环境
- **操作系统**：Ubuntu 24.04 LTS（x86_64）— 内核 6.17
- **Shell**：bash
- **Go**：1.26.1 linux/amd64（通过 snap 安装）
- **Node.js**：v24.14.1
- **npm**：11.11.0
- **Docker**：29.3.1（需 `sudo` 执行或将当前用户加入 docker 组）
- **Docker Compose**：v5.1.1
- **MySQL**：通过 Docker 容器运行（`docker-sync-mysql-dev`），映射端口 3306

### 服务启动

#### 准备 MySQL（如本机未安装 MySQL）
```bash
# 使用 Docker 启动 MySQL 8.0（首次需拉取镜像）
sudo docker run -d \
  --name docker-sync-mysql-dev \
  -p 3306:3306 \
  -e MYSQL_ROOT_PASSWORD=<REDACTED_PASSWORD> \
  -e MYSQL_DATABASE=docker_sync \
  mysql:8.0 --default-authentication-plugin=mysql_native_password

# 确认端口已监听
ss -ltnp | grep ':3306'
```

#### 后端（固定端口 8080）
```bash
go run main.go
```

#### 前端（固定端口 3000）
```bash
cd web
npm install   # 首次需安装依赖
npm run dev
```

### 访问地址
- **前端**：http://localhost:3000
- **后端 API**：http://localhost:8080/api/v1
- **Swagger UI**：http://localhost:8080/api/v1/docs.html
- **Swagger JSON**：http://localhost:8080/api/v1/swagger.json
- **健康检查**：http://localhost:8080/api/v1/health

### 开发注意

#### 日志
- **后端日志**：`logs/app.log`
- **查看**：`tail -f logs/app.log`

#### 重启前后端前释放端口
- **前端**：占用 **3000** 时，先结束占用进程再启动 `npm run dev`
- **后端**：占用 **8080** 时，先结束占用进程再启动 `go run main.go`

```bash
# 查看占用某端口的进程
ss -tlnp | grep ':3000'
# 或使用 lsof（需安装：sudo apt install lsof）
lsof -iTCP:3000 -sTCP:LISTEN

# 按 PID 结束进程
kill <PID>
# 仍不退出时可强制：
kill -9 <PID>

# 一行结束监听某端口的进程（谨慎使用）
kill $(lsof -t -i:3000)   # 前端
kill $(lsof -t -i:8080)   # 后端
```

#### MySQL 管理（Docker 方式）
```bash
# 查看容器状态
sudo docker ps --filter name=mysql

# 查看 MySQL 日志
sudo docker logs docker-sync-mysql-dev --tail 50

# 进入 MySQL 命令行
sudo docker exec -it docker-sync-mysql-dev mysql -uroot -p<REDACTED_PASSWORD>

# 停止 / 启动 / 重启
sudo docker stop docker-sync-mysql-dev
sudo docker start docker-sync-mysql-dev
sudo docker restart docker-sync-mysql-dev
```

#### 代码变更与重启
- 修改前端或后端代码后，需**重启对应服务**
- 前端 Vite 有热更新能力，大多数修改无需手动重启
- 后端 Go 无热更新，修改代码后必须重新 `go run main.go`

### 自动化测试

#### Chrome DevTools
可用 Chrome DevTools MCP 做页面与接口相关自动化：
- 点击、输入、导航等
- 配置类表单的完整性校验
- 前后端联调验证
- 界面是否按预期渲染

通过 Chrome DevTools MCP 生成的文件请放在项目根目录下的 `ChromeDevTools-Files/`（若不存在请先创建）。

#### 功能位置
若不确定某功能在界面何处，可直接询问维护者。

#### 常见测试场景
1. **配置**：Git 保存、校验、切换
2. **同步**：单条与批量
3. **状态**：进度与结果
4. **异常**：错误提示是否合理

### 开发工作流建议

1. **环境**：确认 MySQL 容器运行中、端口空闲，启动前后端
2. **开发**：按需求改前端或后端
3. **重启**：后端改代码后重启 `go run main.go`；前端 Vite 通常自动热更新
4. **验证**：必要时用 Chrome DevTools MCP 等工具自测
5. **确认**：功能与日志无异常

## 部署

### Docker 方式
1. **前后端分离**：`deploy/docker-signal/`
   - 前后端各一容器，适合开发与微服务拆分

2. **一体化**：`deploy/docker-all/`
   - 单容器内前后端，便于简化生产部署

### 环境变量
- 数据库连接
- Git 仓库凭据
- 阿里云镜像配置
- 服务与日志相关项

## 故障排查

### 常见问题
1. **数据库**：MySQL 容器是否运行（`sudo docker ps`）、账号密码与 `config.yaml` 是否一致
2. **Git**：仓库地址、Token、分支与权限
3. **同步失败**：GitHub Actions 运行状态与日志
4. **前端构建**：Node 依赖是否安装完整（`cd web && npm install`）
5. **端口冲突**：用 `ss -tlnp` 查看并结束占用进程
6. **Docker 权限**：命令需加 `sudo`，或将用户加入 docker 组（`sudo usermod -aG docker $USER`）

### 健康检查与日志
- 健康检查接口：`/api/v1/health`
- 服务状态：`make health-check`
- 日志：`logs/app.log` 或 `make docker-logs`

## 安全说明

- 同步相关接口限流
- 敏感配置加密存储
- CORS 配置
- 请求日志与监控
- 输入校验与清理

## 使用中文回答和询问
