// Package config 提供了应用程序的配置管理功能
//
// 本包负责：
// 1. 配置文件的加载和解析（支持YAML格式）
// 2. 配置结构的定义和验证
// 3. 默认配置值的设置和管理
// 4. 配置参数的类型安全访问
// 5. 数据库连接字符串的生成
//
// 技术特性：
// - Viper: 强大的配置管理库，支持多种格式和来源
// - Mapstructure: 结构化配置映射，支持标签驱动的字段映射
// - 类型安全: 强类型配置结构，编译时检查配置完整性
// - 默认值: 合理的默认配置，降低配置复杂度
//
// 配置文件结构：
// - server: 服务器相关配置（端口、运行模式）
// - database: 数据库连接配置（MySQL连接参数）
// - git: Git仓库配置（Gitee、GitHub集成）
// - aliyun: 阿里云镜像仓库配置
// - log: 日志系统配置（级别、文件、轮转）
// - sync: 同步任务配置（超时、重试等）
//
// 使用方式：
//
//	// 加载配置文件
//	if err := config.LoadConfig("config.yaml"); err != nil {
//	    log.Fatal(err)
//	}
//
//	// 访问配置
//	port := config.AppConfig.Server.Port
//	dsn := config.AppConfig.Database.GetDSN()
//
// Author: Docker Image Sync Platform Team
// Version: 1.0.0
package config

import (
	"fmt"
	"log"

	"github.com/spf13/viper"
)

// Config 应用程序主配置结构
//
// 包含了应用运行所需的所有配置项，通过mapstructure标签
// 与YAML配置文件中的字段进行映射。每个子配置都有独立的
// 结构体定义，便于模块化管理和类型安全访问。
//
// 配置层次：
// - 顶层配置：应用级别的配置组织
// - 模块配置：按功能模块划分的配置组
// - 参数配置：具体的配置参数和值
//
// 字段说明：
// - Server: HTTP服务器配置（端口、模式等）
// - Database: 数据库连接配置（MySQL参数）
// - Git: Git仓库集成配置（Gitee、GitHub）
// - Aliyun: 阿里云镜像仓库配置
// - Log: 日志系统配置（级别、文件管理）
// - Sync: 同步任务配置（超时、策略等）
type Config struct {
	Server        ServerConfig        `mapstructure:"server"`
	Database      DatabaseConfig      `mapstructure:"database"`
	Git           GitConfig           `mapstructure:"git"`
	Aliyun        AliyunConfig        `mapstructure:"aliyun"`
	Log           LogConfig           `mapstructure:"log"`
	Sync          SyncConfig          `mapstructure:"sync"`
	Auth          AuthConfig          `mapstructure:"auth"`
	GitHubActions GitHubActionsConfig `mapstructure:"github_actions"`
	Security      SecurityConfig      `mapstructure:"security"`
	// 接口同步（images-repo-sync）引擎的运行参数；连接信息（地址/账号/密码）不在这里，
	// 由 Web「系统配置」页维护并存放于数据库
	ImagesRepoSync ImagesRepoSyncRuntimeConfig `mapstructure:"images_repo_sync"`
}

// ImagesRepoSyncRuntimeConfig 接口同步引擎运行参数
type ImagesRepoSyncRuntimeConfig struct {
	TaskTimeoutMinutes int `mapstructure:"task_timeout_minutes"` // 单个同步任务从提交到结束的最长等待时间（分钟），超时按失败处理
}

// AuthConfig 认证配置
type AuthConfig struct {
	JWTSecret            string `mapstructure:"jwt_secret"`
	TokenExpiry          string `mapstructure:"token_expiry"`
	RememberMeExpiry     string `mapstructure:"remember_me_expiry"`
	AutoLogoutMinutes    int    `mapstructure:"auto_logout_minutes"`
	DefaultAdminUsername string `mapstructure:"default_admin_username"`
	DefaultAdminPassword string `mapstructure:"default_admin_password"`
}

// ServerConfig 服务器配置
type ServerConfig struct {
	Port string `mapstructure:"port"`
	Mode string `mapstructure:"mode"`
}

// DatabaseConfig 数据库配置
type DatabaseConfig struct {
	Host      string `mapstructure:"host"`
	Port      int    `mapstructure:"port"`
	Username  string `mapstructure:"username"`
	Password  string `mapstructure:"password"`
	Database  string `mapstructure:"database"`
	Charset   string `mapstructure:"charset"`
	ParseTime bool   `mapstructure:"parse_time"`
	Loc       string `mapstructure:"loc"`
}

// GitConfig Git配置
type GitConfig struct {
	RepositoryType string     `mapstructure:"repository_type"`
	Gitee          GiteeConfig `mapstructure:"gitee"`
	GitHub         GitHubConfig `mapstructure:"github"`
}

// GiteeConfig Gitee配置
type GiteeConfig struct {
	RepoURL   string `mapstructure:"repo_url"`
	Username  string `mapstructure:"username"`
	Password  string `mapstructure:"password"`
	Token     string `mapstructure:"token"` // 访问令牌，优先使用Token认证
	Email     string `mapstructure:"email"`
	Branch    string `mapstructure:"branch"`
	// LocalPath string `mapstructure:"local_path"` // API模式下不再需要
}

// GitHubConfig GitHub配置
type GitHubConfig struct {
	RepoURL   string `mapstructure:"repo_url"`
	Username  string `mapstructure:"username"`
	Token     string `mapstructure:"token"`
	Email     string `mapstructure:"email"`
	Branch    string `mapstructure:"branch"`
	// LocalPath string `mapstructure:"local_path"` // API模式下不再需要
}

// AliyunConfig 阿里云配置
type AliyunConfig struct {
	Registry  string `mapstructure:"registry"`
	Namespace string `mapstructure:"namespace"`
	Username  string `mapstructure:"username"`
	Password  string `mapstructure:"password"`
}

// LogConfig 日志配置
type LogConfig struct {
	Level      string `mapstructure:"level"`
	FilePath   string `mapstructure:"file_path"`
	MaxSize    int    `mapstructure:"max_size"`
	MaxBackups int    `mapstructure:"max_backups"`
	MaxAge     int    `mapstructure:"max_age"`
}

// SyncConfig 同步配置
type SyncConfig struct {
	TimeoutMinutes       int `mapstructure:"timeout_minutes"`        // 同步任务超时时间（分钟）
	MaxConcurrentJobs    int `mapstructure:"max_concurrent_jobs"`    // 最大并发同步任务数
}

// GitHubActionsConfig GitHub Actions 工作流配置
type GitHubActionsConfig struct {
	WorkflowFile               string `mapstructure:"workflow_file"`
	APITimeoutSeconds          int    `mapstructure:"api_timeout_seconds"`
	StatusCheckIntervalSeconds int    `mapstructure:"status_check_interval_seconds"`
}

// SecurityConfig 安全相关配置
type SecurityConfig struct {
	RateLimit RateLimitConfig `mapstructure:"rate_limit"`
	CORS      CORSConfig      `mapstructure:"cors"`
}

// RateLimitConfig API 限流配置
type RateLimitConfig struct {
	RequestsPerMinute int `mapstructure:"requests_per_minute"`
	Burst             int `mapstructure:"burst"`
}

// CORSConfig CORS 跨域配置
type CORSConfig struct {
	AllowedOrigins []string `mapstructure:"allowed_origins"`
	AllowedMethods []string `mapstructure:"allowed_methods"`
	AllowedHeaders []string `mapstructure:"allowed_headers"`
}

var AppConfig *Config

// LoadConfig 加载配置文件
func LoadConfig(configPath string) error {
	viper.SetConfigFile(configPath)
	viper.SetConfigType("yaml")

	// 设置默认值
	setDefaults()

	// 启用环境变量支持
	viper.AutomaticEnv()

	// 设置环境变量前缀（可选）
	// viper.SetEnvPrefix("APP")

	// 设置环境变量键名映射
	setupEnvKeyMapping()

	// 读取配置文件（如果文件不存在，仅使用默认值和环境变量）
	if err := viper.ReadInConfig(); err != nil {
		log.Printf("警告: 无法读取配置文件 %s: %v，将使用默认值和环境变量", configPath, err)
	} else {
		log.Printf("配置文件加载成功: %s", configPath)
	}

	AppConfig = &Config{}
	if err := viper.Unmarshal(AppConfig); err != nil {
		return fmt.Errorf("解析配置失败: %w", err)
	}

	log.Printf("配置加载完成，优先级: 环境变量 > 配置文件 > 默认值")
	return nil
}

// setupEnvKeyMapping 设置环境变量键名映射
func setupEnvKeyMapping() {
	// 服务器配置
	viper.BindEnv("server.host", "SERVER_HOST")
	viper.BindEnv("server.port", "APP_PORT")
	viper.BindEnv("server.mode", "GIN_MODE")

	// 数据库配置
	viper.BindEnv("database.host", "DB_HOST")
	viper.BindEnv("database.port", "DB_PORT")
	viper.BindEnv("database.username", "DB_USERNAME")
	viper.BindEnv("database.password", "DB_PASSWORD")
	viper.BindEnv("database.database", "DB_DATABASE")
	viper.BindEnv("database.charset", "DB_CHARSET")
	viper.BindEnv("database.parse_time", "DB_PARSE_TIME")
	viper.BindEnv("database.loc", "DB_LOC")

	// Git配置 - Gitee
	viper.BindEnv("git.gitee.repo_url", "GITEE_REPO_URL")
	viper.BindEnv("git.gitee.username", "GITEE_USERNAME")
	viper.BindEnv("git.gitee.password", "GITEE_PASSWORD")
	viper.BindEnv("git.gitee.token", "GITEE_TOKEN")
	viper.BindEnv("git.gitee.email", "GITEE_EMAIL")
	viper.BindEnv("git.gitee.branch", "GITEE_BRANCH")
	viper.BindEnv("git.gitee.local_path", "GITEE_LOCAL_PATH")

	// Git配置 - GitHub
	viper.BindEnv("git.github.repo_url", "GITHUB_REPO_URL")
	viper.BindEnv("git.github.username", "GITHUB_USERNAME")
	viper.BindEnv("git.github.token", "GITHUB_TOKEN")
	viper.BindEnv("git.github.email", "GITHUB_EMAIL")
	viper.BindEnv("git.github.branch", "GITHUB_BRANCH")
	viper.BindEnv("git.github.local_path", "GITHUB_LOCAL_PATH")



	// 阿里云配置
	viper.BindEnv("aliyun.registry", "ALIYUN_REGISTRY")
	viper.BindEnv("aliyun.namespace", "ALIYUN_NAMESPACE")
	viper.BindEnv("aliyun.username", "ALIYUN_USERNAME")
	viper.BindEnv("aliyun.password", "ALIYUN_PASSWORD")

	// 日志配置
	viper.BindEnv("log.level", "LOG_LEVEL")
	viper.BindEnv("log.file_path", "LOG_FILE_PATH")

	// 认证配置
	viper.BindEnv("auth.jwt_secret", "JWT_SECRET")
	viper.BindEnv("auth.default_admin_username", "DEFAULT_ADMIN_USERNAME")
	viper.BindEnv("auth.default_admin_password", "DEFAULT_ADMIN_PASSWORD")

	// 接口同步引擎运行参数
	viper.BindEnv("images_repo_sync.task_timeout_minutes", "IMAGES_REPO_SYNC_TASK_TIMEOUT_MINUTES")
}

// setDefaults 设置默认配置值
func setDefaults() {
	viper.SetDefault("server.port", "8080")
	viper.SetDefault("server.mode", "debug")

	viper.SetDefault("database.host", "localhost")
	viper.SetDefault("database.port", 3306)
	viper.SetDefault("database.charset", "utf8mb4")
	viper.SetDefault("database.parse_time", true)
	viper.SetDefault("database.loc", "Local")

	viper.SetDefault("log.level", "info")
	viper.SetDefault("log.file_path", "./logs/app.log")
	viper.SetDefault("log.max_size", 100)
	viper.SetDefault("log.max_backups", 3)
	viper.SetDefault("log.max_age", 28)

	viper.SetDefault("sync.timeout_minutes", 30)

	viper.SetDefault("github_actions.workflow_file", "docker.yaml")
	viper.SetDefault("github_actions.api_timeout_seconds", 30)
	viper.SetDefault("github_actions.status_check_interval_seconds", 60)

	viper.SetDefault("security.rate_limit.requests_per_minute", 100)
	viper.SetDefault("security.rate_limit.burst", 10)
	viper.SetDefault("security.cors.allowed_origins", []string{"*"})
	viper.SetDefault("security.cors.allowed_methods", []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"})
	viper.SetDefault("security.cors.allowed_headers", []string{"*"})

	viper.SetDefault("auth.jwt_secret", "docker-sync-platform-jwt-secret-change-me")
	viper.SetDefault("auth.token_expiry", "24h")
	viper.SetDefault("auth.remember_me_expiry", "168h")
	viper.SetDefault("auth.auto_logout_minutes", 30)
	viper.SetDefault("auth.default_admin_username", "admin")
	viper.SetDefault("auth.default_admin_password", "admin123")

	// 大镜像批量同步耗时远超 GitHub Actions 路径，默认放宽到 3 小时
	viper.SetDefault("images_repo_sync.task_timeout_minutes", 180)
}

// GetDSN 获取数据库连接字符串
func (c *DatabaseConfig) GetDSN() string {
	return fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=%s&parseTime=%t&loc=%s",
		c.Username, c.Password, c.Host, c.Port, c.Database, c.Charset, c.ParseTime, c.Loc)
}
