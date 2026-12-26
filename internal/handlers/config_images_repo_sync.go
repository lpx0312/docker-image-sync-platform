// Package handlers — config_images_repo_sync.go 实现「接口同步服务」连接配置的 HTTP 处理器。
//
// 连接信息（服务地址、账号、密码、Docker Hub 代理域名、默认架构）存于 system_configs 表，
// 由 Web「系统配置 → 接口同步服务」维护；密码自动加密，接口回显时以 *** 占位。
package handlers

import (
	"context"
	"net/http"
	"strings"
	"time"

	"docker-image-sync-platform/internal/logger"
	"docker-image-sync-platform/internal/models"
	"docker-image-sync-platform/internal/services"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// passwordMask 配置回显时替代明文密码的占位符；更新时提交该值表示不修改密码
const passwordMask = "***"

// imagesRepoSyncConfigVO 配置回显视图（不含明文密码）
func imagesRepoSyncConfigVO(cfg services.ImagesRepoSyncConfig) gin.H {
	password := ""
	if cfg.Password != "" {
		password = passwordMask
	}
	return gin.H{
		"base_url":         cfg.BaseURL,
		"username":         cfg.Username,
		"password":         password,
		"docker_hub_proxy": cfg.DockerHubProxy,
		"default_arch":     cfg.DefaultArch,
		"configured":       cfg.IsConfigured(),
	}
}

// resolveImagesRepoSyncPassword 密码为空或占位符时沿用已保存的密码
func (h *ConfigHandler) resolveImagesRepoSyncPassword(submitted string) string {
	submitted = strings.TrimSpace(submitted)
	if submitted == "" || submitted == passwordMask {
		return h.configService.GetImagesRepoSyncConfig().Password
	}
	return submitted
}

// GetImagesRepoSyncConfig 获取接口同步服务配置
//
// HTTP方法: GET
// 路径: /api/v1/config/images-repo-sync
func (h *ConfigHandler) GetImagesRepoSyncConfig(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"status": "success",
		"data":   imagesRepoSyncConfigVO(h.configService.GetImagesRepoSyncConfig()),
	})
}

// UpdateImagesRepoSyncConfig 更新接口同步服务配置
//
// HTTP方法: PUT
// 路径: /api/v1/config/images-repo-sync
//
// 请求体: base_url、username、password（留空或 *** 表示不修改）、docker_hub_proxy、default_arch
func (h *ConfigHandler) UpdateImagesRepoSyncConfig(c *gin.Context) {
	var req services.ImagesRepoSyncConfig
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "message": "请求参数格式错误"})
		return
	}

	req.BaseURL = strings.TrimSpace(req.BaseURL)
	req.Username = strings.TrimSpace(req.Username)
	if req.BaseURL == "" || req.Username == "" {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "message": "服务地址和用户名不能为空"})
		return
	}
	if req.DefaultArch != "" && !models.IsValidSyncArch(req.DefaultArch) {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "message": "默认架构只能是 " + models.SyncArchHelp})
		return
	}
	req.Password = h.resolveImagesRepoSyncPassword(req.Password)
	if req.Password == "" {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "message": "请填写登录密码"})
		return
	}

	if err := h.configService.SetImagesRepoSyncConfig(req); err != nil {
		logger.Logger.Error("保存接口同步服务配置失败", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": "保存接口同步服务配置失败"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"status": "success", "message": "接口同步服务配置已保存"})
}

// TestImagesRepoSyncConnection 测试接口同步服务连接（健康检查 + 登录）
//
// HTTP方法: POST
// 路径: /api/v1/config/images-repo-sync/test
//
// 请求体与更新接口相同；密码留空或 *** 时使用已保存的密码，便于「先保存再测试」。
func (h *ConfigHandler) TestImagesRepoSyncConnection(c *gin.Context) {
	var req services.ImagesRepoSyncConfig
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "message": "请求参数格式错误"})
		return
	}

	req.BaseURL = strings.TrimSpace(req.BaseURL)
	req.Username = strings.TrimSpace(req.Username)
	if req.BaseURL == "" || req.Username == "" {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "message": "服务地址和用户名不能为空"})
		return
	}
	req.Password = h.resolveImagesRepoSyncPassword(req.Password)
	if req.Password == "" {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "message": "请填写登录密码"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()

	if err := services.NewImagesRepoSyncClient(req).TestConnection(ctx); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"status":  "error",
			"message": "接口同步服务连接失败",
			"error":   err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{"status": "success", "message": "接口同步服务连接成功"})
}
