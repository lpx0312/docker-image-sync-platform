// Package main 是Docker镜像同步平台的主程序入口
//
// 本程序提供了一个完整的Docker镜像同步解决方案，支持：
// - 从Gitee/GitHub等Git仓库同步Docker镜像配置
// - 自动推送镜像到阿里云容器镜像服务
// - 提供Web界面进行镜像管理和状态监控
// - 支持批量同步和单个镜像同步
// - 集成GitHub Actions工作流监控
//
// 架构说明：
// - 使用Gin框架提供RESTful API服务
// - 使用GORM进行数据库操作
// - 使用Zap进行结构化日志记录
// - 支持优雅关闭和信号处理
//
// 启动方式：
//
//	go run main.go
//	或
//	./docker-sync-platform
//
// 环境要求：
// - Go 1.21+
// - MySQL 8.0+
// - Git客户端
// - Docker环境（用于镜像操作）
//
// 配置文件：config.yaml
// 日志输出：logs/app.log
// 数据库：MySQL（自动创建表结构）
//
// Author: Docker Image Sync Platform Team
// Version: 1.0.0
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"docker-image-sync-platform/internal/config"
	"docker-image-sync-platform/internal/database"
	"docker-image-sync-platform/internal/handlers"
	"docker-image-sync-platform/internal/logger"
	"docker-image-sync-platform/internal/middleware"
	"docker-image-sync-platform/internal/models"
	"docker-image-sync-platform/internal/services"

	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
	"go.uber.org/zap"
	"golang.org/x/time/rate"
)

// appServices 聚合第二阶段初始化出的全部业务服务与处理器，
// 供 setupRouter 装配路由使用（抽取为结构体便于测试注入）。
type appServices struct {
	logrusLogger   *logrus.Logger
	encryption     *services.EncryptionService
	gitFactory     *services.GitServiceFactory
	configService  *services.ConfigService
	authService    *services.AuthService
	roleService    *services.RoleService
	syncHandler    *handlers.SyncHandler
	imageHandler   *handlers.ImageHandler
	configHandler  *handlers.ConfigHandler
	authHandler    *handlers.AuthHandler
	roleHandler    *handlers.RoleHandler
	acrTagEncrypt  *services.EncryptionService
}

// main 是应用程序的主入口点
func main() {
	if err := run(); err != nil {
		if logger.Logger != nil {
			logger.Logger.Fatal(err.Error())
		} else {
			log.Fatalf("%v", err)
		}
	}
}

// run 承载原 main() 的完整启动流程：基础组件 -> 业务服务 -> 路由 -> HTTP 服务
func run() error {
	// ========================================================================
	// 第一阶段：基础组件初始化
	// ========================================================================

	// 加载应用配置文件
	// 从config.yaml文件中读取数据库连接、服务器端口、Git配置等信息
	if err := config.LoadConfig("config.yaml"); err != nil {
		return fmt.Errorf("加载配置失败: %w", err)
	}

	// 初始化结构化日志系统
	// 使用Zap库提供高性能的结构化日志记录
	// 日志将输出到控制台和文件（logs/app.log）
	if err := logger.InitLogger(); err != nil {
		return fmt.Errorf("初始化日志失败: %w", err)
	}
	defer logger.Logger.Sync() // 确保程序退出前刷新日志缓冲区

	// 初始化数据库连接
	// 连接到MySQL数据库，使用连接池管理数据库连接
	if err := database.InitDatabase(); err != nil {
		return fmt.Errorf("初始化数据库失败: %w", err)
	}
	defer database.CloseDatabase() // 确保程序退出前关闭数据库连接

	// 自动迁移数据库表结构
	// 根据模型定义自动创建或更新数据库表
	// 包括：images表、sync_tasks表等
	if err := database.AutoMigrate(); err != nil {
		return fmt.Errorf("数据库表迁移失败: %w", err)
	}

	// 检查并迁移加密密钥（从旧默认密钥迁移到新的 ENCRYPTION_KEY）
	if err := database.MigrateEncryptionKeys(); err != nil {
		return fmt.Errorf("加密密钥迁移失败: %w", err)
	}

	// ========================================================================
	// 第二阶段：业务服务初始化
	// ========================================================================

	app, err := initBusinessServices()
	if err != nil {
		return err
	}

	// 接管重启前未结束的接口同步任务（重新订阅服务端事件流）
	app.syncHandler.ResumeImagesRepoSyncTasks()

	// ========================================================================
	// 第三阶段：HTTP服务器和路由配置
	// ========================================================================

	router := setupRouter(app)

	return runServer(router, app.syncHandler)
}

// initBusinessServices 初始化全部业务服务与HTTP处理器（原 main() 第二阶段）
func initBusinessServices() (*appServices, error) {
	// 创建logrus logger用于配置服务
	// 配置服务需要logrus.Logger，这里创建一个简单的实例
	logrusLogger := logrus.New()
	logrusLogger.SetLevel(logrus.InfoLevel)

	// 初始化加密服务
	// 负责敏感信息的加密解密
	encryptionService, err := services.NewEncryptionService(logrusLogger)
	if err != nil {
		return nil, fmt.Errorf("初始化加密服务失败: %w", err)
	}

	// 初始化Git服务工厂
	// 负责根据配置动态选择Git服务（Gitee/GitHub）
	gitServiceFactory := services.NewGitServiceFactory(encryptionService)

	// 记录Git优化服务状态
	logger.Logger.Info("Git服务工厂初始化完成",
		zap.Bool("use_optimized", gitServiceFactory.IsUsingOptimized()),
		zap.String("default_mode", "sparse_checkout"))

	// 初始化配置服务
	// 负责数据库配置的CRUD操作和加密解密
	configService := services.NewConfigService(database.DB, encryptionService, logrusLogger)

	// 初始化认证服务和角色/用户服务
	authService := services.NewAuthService()
	roleService := services.NewRoleService(database.DB)
	userService := services.NewUserService(database.DB, authService, roleService)

	// 初始化HTTP请求处理器
	syncHandler := handlers.NewSyncHandler(gitServiceFactory)
	imageHandler := handlers.NewImageHandler()
	configHandler := handlers.NewConfigHandler(gitServiceFactory, configService)
	authHandler := handlers.NewAuthHandler(authService, userService)
	roleHandler := handlers.NewRoleHandler(roleService)

	// TODO: 定时任务初始化
	// 可以在这里添加定时任务，用于：
	// - 监控长时间运行的同步任务
	// - 定期清理过期的日志和临时文件
	// - 定期检查镜像状态和健康度

	return &appServices{
		logrusLogger:  logrusLogger,
		encryption:    encryptionService,
		gitFactory:    gitServiceFactory,
		configService: configService,
		authService:   authService,
		roleService:   roleService,
		syncHandler:   syncHandler,
		imageHandler:  imageHandler,
		configHandler: configHandler,
		authHandler:   authHandler,
		roleHandler:   roleHandler,
		acrTagEncrypt: encryptionService,
	}, nil
}

// setupRouter 创建Gin路由器并注册全部中间件与路由（原 main() 第三阶段）
func setupRouter(app *appServices) *gin.Engine {
	// 设置Gin框架运行模式
	// release模式：生产环境，禁用调试信息，提高性能
	// debug模式：开发环境，输出详细的调试信息
	if config.AppConfig.Server.Mode == "release" {
		gin.SetMode(gin.ReleaseMode)
	}

	// 创建Gin路由器实例
	// 使用gin.New()而不是gin.Default()以便自定义中间件
	router := gin.New()

	// ========================================================================
	// 中间件配置（按执行顺序）
	// ========================================================================

	// 1. 请求日志中间件
	// 记录每个HTTP请求的详细信息（方法、路径、状态码、响应时间等）
	router.Use(middleware.RequestLogger(logger.Logger))

	// 2. 错误处理中间件
	// 统一处理和记录应用程序中的错误
	router.Use(middleware.ErrorHandler(logger.Logger))

	// 3. CORS跨域中间件
	// 允许前端应用从不同域名访问API
	router.Use(middleware.CORS())

	// 4. 请求体大小限制
	// 全局兜底防止超大请求体耗尽内存（批量同步等场景另有数量级校验）
	router.Use(middleware.BodySizeLimit(5 << 20))

	// 5. 全局限流中间件
	// 防止API被恶意调用，保护服务器资源
	// 限制：每秒100个请求，突发允许200个请求
	router.Use(middleware.RateLimit(rate.Limit(100), 200))

	// ========================================================================
	// 静态文件服务配置
	// ========================================================================

	// 前端静态资源服务
	// 为Vue.js构建的前端应用提供静态文件服务
	router.Static("/static", "./web/dist/static")               // CSS、JS、图片等静态资源
	router.StaticFile("/", "./web/dist/index.html")             // 前端应用入口页面
	router.StaticFile("/favicon.ico", "./web/dist/favicon.ico") // 网站图标

	// SPA history 路由兜底：非 API 的未匹配路径返回前端入口页，
	// 否则刷新或深链接 /sync、/images/2/argocd/tags 等前端路由会得到后端 404；
	// API 未知路径保持 JSON 404，不混入 HTML
	router.NoRoute(func(c *gin.Context) {
		if strings.HasPrefix(c.Request.URL.Path, "/api/") {
			c.JSON(http.StatusNotFound, gin.H{"error": "接口不存在"})
			return
		}
		c.File("./web/dist/index.html")
	})

	// ========================================================================
	// API路由配置
	// ========================================================================

	api := router.Group("/api/v1")
	{
		// 公开接口（无需认证）
		api.GET("/health", func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{
				"status":    "ok",
				"timestamp": time.Now().Unix(),
				"version":   "1.0.0",
			})
		})

		api.Static("/docs", "./docs")
		api.StaticFile("/docs.html", "./docs/swagger-ui.html")
		api.StaticFile("/swagger.json", "./docs/swagger.json")

		// 认证接口（公开）
		auth := api.Group("/auth")
		{
			auth.POST("/login", app.authHandler.Login)
		}

		// 需要登录的认证接口
		authProtected := api.Group("/auth")
		authProtected.Use(middleware.AuthRequired(app.authService))
		{
			authProtected.GET("/me", app.authHandler.GetCurrentUser)
			authProtected.PUT("/password", app.authHandler.ChangePassword)
			authProtected.POST("/logout", app.authHandler.Logout)
			authProtected.GET("/roles/options", app.roleHandler.ListRoleOptions)
		}

		// 用户管理接口
		authUsers := api.Group("/auth")
		authUsers.Use(middleware.AuthRequired(app.authService), middleware.PermissionRequired(app.roleService, models.PermUsers))
		{
			authUsers.GET("/login-logs", app.authHandler.GetLoginLogs)
			authUsers.GET("/users", app.authHandler.ListUsers)
			authUsers.POST("/users", app.authHandler.CreateUser)
			authUsers.PUT("/users/:id/status", app.authHandler.UpdateUserStatus)
			authUsers.PUT("/users/:id/role", app.authHandler.UpdateUserRole)
			authUsers.DELETE("/users/:id", app.authHandler.DeleteUser)
			authUsers.PUT("/users/:id/password", app.authHandler.ResetUserPassword)
		}

		// 角色管理接口
		authRoles := api.Group("/auth")
		authRoles.Use(middleware.AuthRequired(app.authService), middleware.PermissionRequired(app.roleService, models.PermRoles))
		{
			authRoles.GET("/permissions", app.roleHandler.ListPermissions)
			authRoles.GET("/roles", app.roleHandler.ListRoles)
			authRoles.POST("/roles", app.roleHandler.CreateRole)
			authRoles.GET("/roles/:id", app.roleHandler.GetRole)
			authRoles.PUT("/roles/:id", app.roleHandler.UpdateRole)
			authRoles.DELETE("/roles/:id", app.roleHandler.DeleteRole)
		}

		// 以下所有业务接口需要登录
		protected := api.Group("")
		protected.Use(middleware.AuthRequired(app.authService))
		{
			syncGroup := protected.Group("/sync")
			syncGroup.Use(middleware.PermissionRequired(app.roleService, models.PermSync))
			{
				syncGroup.POST("/submit", middleware.SyncRateLimit(), app.syncHandler.SubmitSync)
				syncGroup.POST("/batch", middleware.SyncRateLimit(), app.syncHandler.SubmitBatchSync)
				syncGroup.POST("/batch/mock", middleware.SyncRateLimit(), app.syncHandler.SubmitMockBatchSync)
				syncGroup.GET("/status/:taskId", app.syncHandler.GetSyncStatus)
				syncGroup.GET("/batch/status/:taskId", app.syncHandler.GetBatchSyncStatus)
				syncGroup.GET("/history", app.syncHandler.GetSyncHistory)
				syncGroup.GET("/suggest-acr", app.syncHandler.SuggestAcr)
				syncGroup.POST("/check-acr", app.syncHandler.CheckAcr)
				syncGroup.GET("/engines", app.syncHandler.GetSyncEngines)
				syncGroup.GET("/target-preview", app.syncHandler.GetSyncTargetPreview)
				syncGroup.GET("/logs/:taskId", app.syncHandler.GetSyncLogs)
			}

			images := protected.Group("/images")
			images.Use(middleware.PermissionRequiredAny(app.roleService, models.PermSync, models.PermImages))
			{
				images.GET("/list", app.imageHandler.GetImages)
				images.GET("/stats", app.imageHandler.GetImageStats)
				images.POST("/batch-check", app.imageHandler.BatchCheckImages)
				images.GET("/:id", app.imageHandler.GetImage)
				images.DELETE("/:id", app.imageHandler.DeleteImage)
				images.POST("/:id/retry", app.syncHandler.RetrySync)
				images.POST("/:id/check", app.imageHandler.CheckImageExists)
			}

			github := protected.Group("/github")
			github.Use(middleware.PermissionRequired(app.roleService, models.PermGitHub))
			{
				github.GET("/runs", func(c *gin.Context) {
					page := 1
					perPage := 10
					if p := c.Query("page"); p != "" {
						if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 {
							page = parsed
						}
					}
					if pp := c.Query("per_page"); pp != "" {
						if parsed, err := strconv.Atoi(pp); err == nil && parsed > 0 && parsed <= 100 {
							perPage = parsed
						}
					}
					status := c.Query("status")
					githubAPIService := app.gitFactory.GetGitHubAPIService()
					runs, err := githubAPIService.ListWorkflowRuns(page, perPage, status)
					if err != nil {
						logger.Logger.Error("GitHub API 调用失败", zap.Error(err))
						c.JSON(http.StatusInternalServerError, gin.H{"error": "GitHub API 调用失败，请稍后重试"})
						return
					}
					c.JSON(http.StatusOK, runs)
				})

				github.GET("/runs/:runId", func(c *gin.Context) {
					runID := c.Param("runId")
					githubAPIService := app.gitFactory.GetGitHubAPIService()
					run, err := githubAPIService.GetWorkflowRunDetails(runID)
					if err != nil {
						logger.Logger.Error("GitHub API 调用失败", zap.Error(err))
						c.JSON(http.StatusInternalServerError, gin.H{"error": "GitHub API 调用失败，请稍后重试"})
						return
					}
					c.JSON(http.StatusOK, run)
				})

				github.GET("/rate-limit", func(c *gin.Context) {
					githubAPIService := app.gitFactory.GetGitHubAPIService()
					rateLimit, err := githubAPIService.CheckRateLimit()
					if err != nil {
						logger.Logger.Error("GitHub API 调用失败", zap.Error(err))
						c.JSON(http.StatusInternalServerError, gin.H{"error": "GitHub API 调用失败，请稍后重试"})
						return
					}
					c.JSON(http.StatusOK, rateLimit)
				})

				github.GET("/actions-usage", func(c *gin.Context) {
					githubAPIService := app.gitFactory.GetGitHubAPIService()
					usage, err := githubAPIService.GetActionsUsage()
					if err != nil {
						logger.Logger.Error("GitHub API 调用失败", zap.Error(err))
						c.JSON(http.StatusInternalServerError, gin.H{"error": "GitHub API 调用失败，请稍后重试"})
						return
					}
					c.JSON(http.StatusOK, usage)
				})
			}

			configGroup := protected.Group("/config")
			configGroup.Use(middleware.PermissionRequired(app.roleService, models.PermConfig))
			{
				configGroup.GET("/status", app.configHandler.GetConfigStatus)
				configGroup.GET("/git-repository", app.configHandler.GetGitRepositoryConfig)
				configGroup.PUT("/git-repository", app.configHandler.UpdateGitRepositoryConfig)
				configGroup.GET("/git", app.configHandler.GetGitConfig)
				configGroup.PUT("/git/gitee", app.configHandler.UpdateGiteeConfig)
				configGroup.PUT("/git/github", app.configHandler.UpdateGitHubConfig)
				configGroup.POST("/git/test", app.configHandler.TestGitConnection)
				configGroup.GET("/git-optimization", app.configHandler.GetGitOptimizationConfig)
				configGroup.PUT("/git-optimization", app.configHandler.UpdateGitOptimizationConfig)
				configGroup.GET("/git-performance", app.configHandler.GetGitPerformanceMetrics)
				configGroup.GET("/git-network-test", app.configHandler.TestGitNetworkQuality)
				configGroup.POST("/git-test-operations", app.configHandler.TestGitOperations)
				configGroup.GET("/aliyun-db", app.configHandler.GetAliyunConfig)
				configGroup.PUT("/aliyun-db", app.configHandler.UpdateAliyunConfig)
				configGroup.POST("/aliyun/test", app.configHandler.TestAliyunConnection)
				configGroup.GET("/images-repo-sync", app.configHandler.GetImagesRepoSyncConfig)
				configGroup.PUT("/images-repo-sync", app.configHandler.UpdateImagesRepoSyncConfig)
				configGroup.POST("/images-repo-sync/test", app.configHandler.TestImagesRepoSyncConnection)
				configGroup.GET("/all", app.configHandler.GetAllConfigs)
			}

			// ACR配置管理
			acrRegistryService := services.NewAcrRegistryService(database.DB, app.encryption)
			acrRegistryHandler := handlers.NewAcrRegistryHandler(acrRegistryService)

			acrRegistriesRead := protected.Group("/acr-registries")
			acrRegistriesRead.Use(middleware.PermissionRequiredAny(app.roleService, models.PermSync, models.PermImages, models.PermConfig))
			{
				acrRegistriesRead.GET("", acrRegistryHandler.GetAll)
				acrRegistriesRead.GET("/default", acrRegistryHandler.GetDefault)
				acrRegistriesRead.GET("/quota-summary", acrRegistryHandler.GetQuotaSummary)
				acrRegistriesRead.GET("/:id", acrRegistryHandler.GetByID)
			}

			acrRegistriesWrite := protected.Group("/acr-registries")
			acrRegistriesWrite.Use(middleware.PermissionRequired(app.roleService, models.PermConfig))
			{
				acrRegistriesWrite.POST("", acrRegistryHandler.Create)
				acrRegistriesWrite.PUT("/:id", acrRegistryHandler.Update)
				acrRegistriesWrite.DELETE("/:id", acrRegistryHandler.Delete)
				acrRegistriesWrite.PUT("/:id/default", acrRegistryHandler.SetDefault)
				acrRegistriesWrite.POST("/:id/test", acrRegistryHandler.TestConnection)
			}

			// 镜像仓库台账管理（ACR / SWR 通用，客户端按仓库类型内部分发）
			acrRepositoryService := services.NewAcrRepositoryService(database.DB, app.encryption)
			acrRepositoryHandler := handlers.NewAcrRepositoryHandler(acrRepositoryService)

			acrRepositories := protected.Group("/acr-repositories")
			acrRepositories.Use(middleware.PermissionRequired(app.roleService, models.PermImages))
			{
				acrRepositories.GET("", acrRepositoryHandler.GetAll)
				acrRepositories.GET("/duplicates", acrRepositoryHandler.GetDuplicates)
				acrRepositories.POST("", acrRepositoryHandler.Create)
				acrRepositories.POST("/batch", acrRepositoryHandler.BatchCreate)
				acrRepositories.POST("/batch-delete", acrRepositoryHandler.BatchDelete)
				acrRepositories.POST("/clean-invalid", acrRepositoryHandler.CleanInvalid)
				acrRepositories.DELETE("/:id", acrRepositoryHandler.Delete)
				acrRepositories.POST("/sync-from-records", acrRepositoryHandler.SyncFromRecords)
				acrRepositories.POST("/import-from-registry", acrRepositoryHandler.ImportFromRegistry)
			}

			// 镜像仓库 Tag 查询（ACR / SWR 通用）
			acrTagHandler := handlers.NewAcrTagHandler(app.acrTagEncrypt)

			acrTags := protected.Group("/acr-tags")
			acrTags.Use(middleware.PermissionRequired(app.roleService, models.PermImages))
			{
				acrTags.GET("", acrTagHandler.GetTags)
				acrTags.GET("/details", acrTagHandler.GetTagsDetails)
				acrTags.GET("/detail", acrTagHandler.GetTagDetail)
			}
		}
	}

	return router
}

// runServer 启动HTTP服务器并阻塞等待系统信号，收到信号后优雅关闭
func runServer(router *gin.Engine, syncHandler *handlers.SyncHandler) error {
	// 创建信号通道，用于接收系统中断信号
	quit := make(chan os.Signal, 1)

	// 注册要监听的系统信号
	// SIGINT: Ctrl+C中断信号
	// SIGTERM: 终止信号（Docker stop等）
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(quit)

	return serveUntilSignal(router, syncHandler, quit)
}

// serveUntilSignal 启动HTTP服务器，阻塞等待 quit 信号后执行优雅关闭。
// 信号通道以参数注入，便于测试在不依赖真实系统信号的情况下验证关闭流程。
func serveUntilSignal(router *gin.Engine, syncHandler *handlers.SyncHandler, quit <-chan os.Signal) error {
	// 创建HTTP服务器实例
	// 配置监听地址和处理器
	srv := &http.Server{
		Addr:    fmt.Sprintf(":%s", config.AppConfig.Server.Port), // 监听端口
		Handler: router,                                           // 路由处理器
	}

	// 在独立的goroutine中启动HTTP服务器
	// 避免阻塞主线程，以便处理优雅关闭信号
	// mode 在启动协程外捕获：协程可能存活到进程退出后（测试场景），
	// 直接读全局 config.AppConfig 会与测试清理的全局恢复产生数据竞争
	mode := config.AppConfig.Server.Mode
	// logger 同理捕获为局部：测试清理会恢复全局 logger.Logger，
	// 存活到测试结束后的协程直接读全局会产生数据竞争
	lg := logger.Logger
	go func() {
		lg.Info("正在启动HTTP服务器",
			zap.String("address", srv.Addr),
			zap.String("mode", mode))

		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			lg.Fatal("启动服务器失败", zap.Error(err))
		}
	}()

	// 阻塞等待中断信号
	<-quit

	logger.Logger.Info("收到关闭信号，正在优雅关闭服务器...")

	// 设置关闭超时时间为30秒
	// 给正在处理的请求充足时间完成，避免强制中断
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 执行优雅关闭
	// 停止接受新请求，等待现有请求完成
	if err := srv.Shutdown(ctx); err != nil {
		logger.Logger.Fatal("服务器强制关闭", zap.Error(err))
	}

	// 等待后台同步协程完成
	logger.Logger.Info("等待后台同步协程完成...")
	syncHandler.Shutdown()

	logger.Logger.Info("服务器已安全关闭")
	return nil
}
