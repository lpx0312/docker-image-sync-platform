// Package handlers — sync_irs.go 实现「接口同步」引擎。
//
// 与 GitHub Actions 引擎并列：processSyncTask 按任务 Engine 分派到这里。流程为
// 登记目标仓库 → 创建 images-repo-sync 任务 → 订阅 SSE 事件流（逐行日志落库、
// 逐条回写镜像状态）→ 任务结束后对账收尾。流断开时退避重连，服务重启后由
// ResumeImagesRepoSyncTasks 重新接管未结束的任务。
package handlers

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"docker-image-sync-platform/internal/config"
	"docker-image-sync-platform/internal/database"
	"docker-image-sync-platform/internal/logger"
	"docker-image-sync-platform/internal/models"
	"docker-image-sync-platform/internal/services"
	"docker-image-sync-platform/internal/utils"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// irsClientFactory 返回接口同步客户端及其连接配置。
// 生产环境按数据库配置即时构建；测试中注入假实现。
type irsClientFactory func() (services.ImagesRepoSyncClient, services.ImagesRepoSyncConfig, error)

// 接口同步事件流的重连退避与日志落库节奏
var irsReconnectBackoff = []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second}

const (
	irsLogFlushInterval = 2 * time.Second // 日志缓冲最长多久落库一次（运行中可查看近实时日志）
	irsLogFlushBatch    = 200              // 每累积多少条事件强制落库一次
	irsLogMaxMessage    = 4000             // 单条日志消息最大保存长度
	irsLogInsertChunk   = 500              // 批量插入日志的每批条数
)

// SetImagesRepoSyncClientFactory 注入接口同步客户端工厂（测试用）
func (h *SyncHandler) SetImagesRepoSyncClientFactory(factory irsClientFactory) {
	h.irsClient = factory
}

// imagesRepoSyncClient 按数据库配置构建接口同步客户端；未配置到可用程度时返回错误
func (h *SyncHandler) imagesRepoSyncClient() (services.ImagesRepoSyncClient, services.ImagesRepoSyncConfig, error) {
	if h.irsClient != nil {
		return h.irsClient()
	}
	cfg := h.gitServiceFactory.GetConfigService().GetImagesRepoSyncConfig()
	if !cfg.IsConfigured() {
		return nil, cfg, fmt.Errorf("接口同步服务未配置，请先在「系统配置 → 接口同步服务」中填写服务地址、账号和密码")
	}
	return services.NewImagesRepoSyncClient(cfg), cfg, nil
}

// imagesRepoSyncConfigured 接口同步引擎是否可用（供表单判断是否展示该选项）
func (h *SyncHandler) imagesRepoSyncConfigured() (services.ImagesRepoSyncConfig, bool) {
	cfg := h.gitServiceFactory.GetConfigService().GetImagesRepoSyncConfig()
	return cfg, cfg.IsConfigured()
}

// NormalizeSyncEngine 规范化同步执行方式：空值与 irs 简写分别映射为标准取值
func NormalizeSyncEngine(engine string) string {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "", models.SyncEngineGitHubActions:
		return models.SyncEngineGitHubActions
	case "irs", models.SyncEngineImagesRepoSync:
		return models.SyncEngineImagesRepoSync
	}
	return strings.TrimSpace(engine)
}

// validateImagesRepoSyncRequest 校验同步方式相关参数（engine 已规范化），返回给用户的错误文案
func validateImagesRepoSyncRequest(engine, syncMode, arch string, acrRegistryID uint) string {
	if !models.IsValidSyncEngine(engine) {
		return "不支持的同步方式: " + engine
	}
	if engine != models.SyncEngineImagesRepoSync {
		if syncMode != "" {
			return "同步类型仅适用于接口同步"
		}
		return ""
	}
	if acrRegistryID == 0 {
		return "接口同步必须指定目标仓库"
	}
	if !models.IsValidSyncMode(syncMode) {
		return "同步类型必须是 flat（单一项目）、preserve_path（保持源项目路径）或 replace_host（仅替换仓库地址）"
	}
	if !models.IsValidSyncArch(arch) {
		return "架构只能是 " + models.SyncArchHelp
	}
	return ""
}

// validateImagesRepoSyncBatchItems 批量接口同步的逐条校验：不允许改 tag，架构须一致。
//
// 前端批量表单把 `redis:7` 拆成 source_image=redis + target_tag=7（源地址不带 tag，
// target_tag 只是选取源 tag），这是允许的；只有源地址自带 tag 且与 target_tag 不一致才算改 tag。
func validateImagesRepoSyncBatchItems(items []models.ImageSyncItem) string {
	archs := map[string]bool{}
	for _, item := range items {
		if item.TargetTag != "" {
			image, srcTag := splitImageAndTag(item.SourceImage)
			if image != item.SourceImage && srcTag != item.TargetTag {
				return fmt.Sprintf("接口同步不支持修改标签: %s 的目标标签 %s 与源标签 %s 不一致", item.SourceImage, item.TargetTag, srcTag)
			}
		}
		if item.Architecture != "" {
			if !models.IsValidSyncArch(item.Architecture) {
				return "架构只能是 " + models.SyncArchHelp
			}
			archs[item.Architecture] = true
		}
	}
	if len(archs) > 1 {
		return "接口同步的批量任务须使用统一的架构"
	}
	return ""
}

// batchImagesRepoSyncArch 批量接口同步的任务级架构：优先请求级，其次取明细中唯一非空值
func batchImagesRepoSyncArch(req *models.BatchSyncRequest) string {
	if req.Architecture != "" {
		return req.Architecture
	}
	for _, item := range req.Images {
		if item.Architecture != "" {
			return item.Architecture
		}
	}
	return ""
}

// registryCredentials 读取目标仓库配置并解密登录密码
func (h *SyncHandler) registryCredentials(acrRegistryID uint) (*models.AcrRegistry, string, error) {
	encryptionSvc := h.gitServiceFactory.GetEncryptionService()
	acr, err := services.NewAcrRegistryService(database.DB, encryptionSvc).GetByID(acrRegistryID)
	if err != nil {
		return nil, "", err
	}
	password, err := encryptionSvc.Decrypt(acr.Password)
	if err != nil {
		return nil, "", fmt.Errorf("解密仓库密码失败: %w", err)
	}
	return acr, password, nil
}

// imagesRepoSyncRegistryName 平台仓库在 images-repo-sync「仓库管理」中的名称
func imagesRepoSyncRegistryName(acr *models.AcrRegistry) string {
	name := strings.TrimSpace(acr.Alias)
	if name == "" {
		name = strings.TrimSpace(acr.Namespace)
	}
	return "disp-" + name
}

// imagesRepoSyncRegistryType 平台仓库类型 → images-repo-sync 仓库类型
func imagesRepoSyncRegistryType(registryType string) string {
	switch registryType {
	case models.RegistryTypeACR, models.RegistryTypeSWR, models.RegistryTypeHarbor:
		return registryType
	default:
		return models.RegistryTypeGeneric
	}
}

// imagesRepoSyncSourceRef 平台记录 → 提交给 images-repo-sync 的源镜像地址（Docker Hub 源改写为代理域名）
func imagesRepoSyncSourceRef(record models.ImageSyncRecord, dockerHubProxy string) string {
	return services.RewriteSourceForImagesRepoSync(buildImageLineFromRecord(record), dockerHubProxy)
}

// runImagesRepoSyncTask 接口同步引擎入口：为任务下待处理记录创建 images-repo-sync 任务并跟踪到结束
func (h *SyncHandler) runImagesRepoSyncTask(taskID string, task models.SyncTask, records []models.ImageSyncRecord) {
	logger.Logger.Info("开始处理接口同步任务",
		zap.String("task_id", taskID),
		zap.String("sync_mode", task.SyncMode),
		zap.Int("image_count", len(records)))

	client, cfg, err := h.imagesRepoSyncClient()
	if err != nil {
		h.handleSyncError(taskID, err.Error())
		return
	}
	if task.AcrRegistryID == 0 {
		h.handleSyncError(taskID, "接口同步必须指定目标仓库")
		return
	}
	acr, password, err := h.registryCredentials(task.AcrRegistryID)
	if err != nil {
		h.handleSyncError(taskID, fmt.Sprintf("获取目标仓库配置失败: %v", err))
		return
	}

	// 任务置运行中；记录保持 pending，直到服务端报告该条开始
	now := time.Now()
	if err := database.DB.Model(&models.SyncTask{}).
		Where("task_id = ?", taskID).
		Updates(map[string]interface{}{
			"status":        models.TaskStatusRunning,
			"started_at":    &now,
			"error_message": "",
		}).Error; err != nil {
		h.handleSyncError(taskID, fmt.Sprintf("更新任务状态失败: %v", err))
		return
	}

	timeout := time.Duration(config.AppConfig.ImagesRepoSync.TaskTimeoutMinutes) * time.Minute
	if timeout <= 0 {
		timeout = 180 * time.Minute
	}
	ctx, cancel := context.WithTimeout(h.ctx, timeout)
	defer cancel()

	// 1. 目标仓库登记（按地址匹配，不存在则创建）
	irsRegistryID, err := client.EnsureRegistry(ctx, services.ImagesRepoSyncRegistryInput{
		Name:     imagesRepoSyncRegistryName(acr),
		Host:     acr.RegistryURL,
		Type:     imagesRepoSyncRegistryType(acr.RegistryType),
		Username: acr.Username,
		Password: password,
	})
	if err != nil {
		h.handleSyncError(taskID, fmt.Sprintf("登记目标仓库失败: %v", err))
		return
	}

	// 2. 创建同步任务
	refs := make([]string, 0, len(records))
	for _, record := range records {
		refs = append(refs, imagesRepoSyncSourceRef(record, cfg.DockerHubProxy))
	}
	arch := task.Arch
	if arch == "" {
		arch = cfg.DefaultArch
	}
	targetProject := acr.Namespace
	if task.SyncMode == models.SyncModeReplaceHost {
		targetProject = ""
	}
	irsTask, err := client.CreateTask(ctx, services.ImagesRepoSyncCreateTaskRequest{
		TargetRegistryIDs: []uint{irsRegistryID},
		Mode:              task.SyncMode,
		TargetProject:     targetProject,
		Arch:              arch,
		Refs:              refs,
	})
	if err != nil {
		h.handleSyncError(taskID, fmt.Sprintf("创建接口同步任务失败: %v", err))
		return
	}

	// 3. 保存服务端任务 ID 与实际使用的架构（未指定时沿用配置的默认架构，回写便于事后查看），按源地址把明细对应到平台记录并回写目标地址
	updates := map[string]interface{}{"irs_task_id": int64(irsTask.ID)}
	if task.Arch == "" {
		updates["arch"] = arch
	}
	if err := database.DB.Model(&models.SyncTask{}).
		Where("task_id = ?", taskID).
		Updates(updates).Error; err != nil {
		logger.Logger.Warn("保存接口同步任务信息失败", zap.String("task_id", taskID), zap.Error(err))
	}
	h.bindImagesRepoSyncItems(taskID, int64(irsTask.ID), irsTask, records, cfg.DockerHubProxy)

	// 4. 跟踪到结束
	state := newImagesRepoSyncTrackState(h, taskID, int64(irsTask.ID))
	state.items = imagesRepoSyncItemMap(records, irsTask, cfg.DockerHubProxy)
	h.trackImagesRepoSyncTask(ctx, taskID, int64(irsTask.ID), acr, client, state)
}

// bindImagesRepoSyncItems 把服务端明细对应到平台记录：写 irs_task_id / irs_item_id / 目标地址
func (h *SyncHandler) bindImagesRepoSyncItems(taskID string, irsTaskID int64, irsTask *services.ImagesRepoSyncTask, records []models.ImageSyncRecord, dockerHubProxy string) {
	for _, item := range irsTask.Items {
		for _, record := range records {
			if imagesRepoSyncSourceRef(record, dockerHubProxy) != item.SourceRef {
				continue
			}
			updates := map[string]interface{}{
				"irs_task_id": irsTaskID,
				"irs_item_id": int64(item.ID),
			}
			if item.TargetRef != "" {
				updates["acr_image"] = item.TargetRef
			}
			if err := database.DB.Model(&models.ImageSyncRecord{}).Where("id = ?", record.ID).Updates(updates).Error; err != nil {
				logger.Logger.Warn("回写接口同步明细失败", zap.Uint("record_id", record.ID), zap.Error(err))
			}
			break
		}
	}
}

// imagesRepoSyncItemMap 服务端明细 ID → 平台记录 ID
func imagesRepoSyncItemMap(records []models.ImageSyncRecord, irsTask *services.ImagesRepoSyncTask, dockerHubProxy string) map[uint]uint {
	items := make(map[uint]uint)
	for _, item := range irsTask.Items {
		for _, record := range records {
			if imagesRepoSyncSourceRef(record, dockerHubProxy) == item.SourceRef {
				items[item.ID] = record.ID
				break
			}
		}
	}
	return items
}

// trackImagesRepoSyncTask 订阅事件流直到任务结束；流断开且任务未结束时退避重连
func (h *SyncHandler) trackImagesRepoSyncTask(ctx context.Context, taskID string, irsTaskID int64, acr *models.AcrRegistry, client services.ImagesRepoSyncClient, state *imagesRepoSyncTrackState) {
	attempt := 0
	for {
		// 每次连接服务端都会重放历史事件，先清空本地缓冲再重新收集，天然去重
		state.resetLogs()
		streamErr := client.StreamTask(ctx, uint(irsTaskID), state.handleEvent)
		state.flushLogs()

		latest, err := client.GetTask(ctx, uint(irsTaskID))
		if err == nil && latest.IsTerminal() {
			h.finalizeImagesRepoSyncTask(taskID, latest, acr)
			return
		}

		if ctx.Err() != nil {
			state.flushLogs()
			if ctx.Err() == context.DeadlineExceeded {
				h.handleSyncError(taskID, "等待接口同步任务超时")
			}
			// 服务关闭：保留 running 状态，重启后由 ResumeImagesRepoSyncTasks 接管
			return
		}
		if err != nil {
			if services.IsImagesRepoSyncNotFound(err) {
				h.handleSyncError(taskID, "接口同步任务在服务端不存在（可能已被清理），请重新提交")
				return
			}
			logger.Logger.Warn("查询接口同步任务状态失败，稍后重试",
				zap.String("task_id", taskID), zap.Int64("irs_task_id", irsTaskID), zap.Error(err))
		} else if streamErr != nil {
			logger.Logger.Warn("接口同步事件流中断，准备重连",
				zap.String("task_id", taskID), zap.Int64("irs_task_id", irsTaskID), zap.Error(streamErr))
		}

		select {
		case <-ctx.Done():
		case <-time.After(irsReconnectBackoff[attempt%len(irsReconnectBackoff)]):
		}
		attempt++
	}
}

// finalizeImagesRepoSyncTask 任务结束后的对账与收尾
func (h *SyncHandler) finalizeImagesRepoSyncTask(taskID string, irsTask *services.ImagesRepoSyncTask, acr *models.AcrRegistry) {
	var records []models.ImageSyncRecord
	if err := database.DB.Where("task_id = ?", taskID).Order("input_order ASC").Find(&records).Error; err != nil {
		h.handleSyncError(taskID, fmt.Sprintf("查询镜像记录失败: %v", err))
		return
	}

	items := make(map[int64]services.ImagesRepoSyncTaskItem, len(irsTask.Items))
	for _, item := range irsTask.Items {
		items[int64(item.ID)] = item
	}

	successCount, failedCount := 0, 0
	for i := range records {
		record := &records[i]
		item, hasItem := items[record.IrsItemID]

		// 仍在进行中或被跳过判定存疑的记录，以服务端明细状态为准
		if hasItem && record.SyncStatus != models.SyncStatusSuccess {
			h.reconcileImagesRepoSyncRecord(record, item)
			record.SyncStatus = imagesRepoSyncItemStatus(item)
			if item.TargetRef != "" && record.ACRImage == "" {
				record.ACRImage = item.TargetRef
			}
		}

		switch record.SyncStatus {
		case models.SyncStatusSuccess:
			successCount++
		case models.SyncStatusFailed, models.SyncStatusSkipped:
			failedCount++
		}
	}

	// 成功记录：架构探测 + 仓库台账登记（网络调用较多，统一在收尾阶段做，不阻塞事件流消费）
	h.postProcessImagesRepoSyncSuccess(records, acr)

	errorMessage := ""
	switch irsTask.Status {
	case services.ImagesRepoSyncTaskStatusFailed:
		errorMessage = irsTask.Error
		if errorMessage == "" {
			errorMessage = "接口同步任务执行失败"
		}
	case services.ImagesRepoSyncTaskStatusCanceled:
		errorMessage = "接口同步任务已取消"
	}

	taskStatus := h.finalizeSyncTask(taskID, len(records), successCount, failedCount, errorMessage)
	logger.Logger.Info("接口同步任务处理完成",
		zap.String("task_id", taskID),
		zap.Int64("irs_task_id", int64(irsTask.ID)),
		zap.String("status", taskStatus),
		zap.Int("success_count", successCount),
		zap.Int("failed_count", failedCount))
}

// reconcileImagesRepoSyncRecord 按服务端明细状态回写单条记录（已完成且一致的记录不重复写）
func (h *SyncHandler) reconcileImagesRepoSyncRecord(record *models.ImageSyncRecord, item services.ImagesRepoSyncTaskItem) {
	status := imagesRepoSyncItemStatus(item)
	if record.SyncStatus == status && (status != models.SyncStatusFailed || record.ErrorMessage != "") {
		return
	}
	completedAt := time.Now()
	if item.FinishedAt != nil {
		completedAt = *item.FinishedAt
	}
	updates := map[string]interface{}{
		"sync_status":  status,
		"completed_at": completedAt,
		"error_message": item.Error,
		"duration":     imagesRepoSyncDuration(record.StartedAt, completedAt),
	}
	if item.TargetRef != "" {
		updates["acr_image"] = item.TargetRef
	}
	if err := database.DB.Model(&models.ImageSyncRecord{}).Where("id = ?", record.ID).Updates(updates).Error; err != nil {
		logger.Logger.Warn("对账回写镜像状态失败", zap.Uint("record_id", record.ID), zap.Error(err))
	}
}

// imagesRepoSyncItemStatus 服务端明细状态 → 平台记录状态
func imagesRepoSyncItemStatus(item services.ImagesRepoSyncTaskItem) string {
	switch item.Status {
	case services.ImagesRepoSyncTaskStatusSuccess:
		return models.SyncStatusSuccess
	case services.ImagesRepoSyncItemStatusSkipped:
		return models.SyncStatusSkipped
	default:
		return models.SyncStatusFailed
	}
}

func imagesRepoSyncDuration(startedAt *time.Time, completedAt time.Time) int64 {
	if startedAt == nil {
		return 0
	}
	return int64(completedAt.Sub(*startedAt).Seconds())
}

// postProcessImagesRepoSyncSuccess 成功记录的架构探测与仓库台账登记
func (h *SyncHandler) postProcessImagesRepoSyncSuccess(records []models.ImageSyncRecord, acr *models.AcrRegistry) {
	repoSvc := services.NewAcrRepositoryService(database.DB, h.gitServiceFactory.GetEncryptionService())
	for i := range records {
		record := &records[i]
		if record.SyncStatus != models.SyncStatusSuccess || record.ACRImage == "" {
			continue
		}
		if record.AcrArchitectures == "" {
			if arches, err := utils.DetectImageArchitecturesInRegistry(record.ACRImage, record.AcrRegistryID); err != nil {
				logger.Logger.Warn("检测镜像架构失败", zap.Error(err), zap.String("acr_image", record.ACRImage))
			} else if err := database.DB.Model(&models.ImageSyncRecord{}).Where("id = ?", record.ID).
				Update("acr_architectures", utils.ArchitecturesToJSON(arches)).Error; err != nil {
				logger.Logger.Warn("回写镜像架构失败", zap.Uint("record_id", record.ID), zap.Error(err))
			}
		}
		if err := repoSvc.EnsureRepository(record.AcrRegistryID, imagesRepoSyncRepositoryName(record.ACRImage, acr)); err != nil {
			logger.Logger.Warn("同步成功后登记仓库台账失败",
				zap.Error(err), zap.Uint("acr_registry_id", record.AcrRegistryID), zap.String("acr_image", record.ACRImage))
		}
	}
}

// imagesRepoSyncRepositoryName 从目标地址提取仓库台账使用的仓库名：去掉仓库地址与默认项目前缀
func imagesRepoSyncRepositoryName(targetRef string, acr *models.AcrRegistry) string {
	repo := strings.TrimPrefix(targetRef, strings.TrimRight(acr.RegistryURL, "/")+"/")
	// 去掉 tag / digest
	if at := strings.LastIndex(repo, "@"); at > 0 {
		repo = repo[:at]
	} else if colon := strings.LastIndex(repo, ":"); colon > strings.LastIndex(repo, "/") {
		repo = repo[:colon]
	}
	if ns := strings.TrimSpace(acr.Namespace); ns != "" && strings.HasPrefix(repo, ns+"/") {
		repo = strings.TrimPrefix(repo, ns+"/")
	}
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return services.ExtractRepoName(targetRef)
	}
	return repo
}

// ResumeImagesRepoSyncTasks 服务启动后接管未结束的接口同步任务：
// 已有服务端任务 ID 的重新订阅事件流；尚未创建服务端任务的直接重新执行
func (h *SyncHandler) ResumeImagesRepoSyncTasks() {
	if database.DB == nil {
		return
	}
	var tasks []models.SyncTask
	if err := database.DB.Where("engine = ? AND status IN (?)", models.SyncEngineImagesRepoSync,
		[]string{models.TaskStatusPending, models.TaskStatusRunning}).Find(&tasks).Error; err != nil {
		logger.Logger.Error("查询未完成的接口同步任务失败", zap.Error(err))
		return
	}

	for i := range tasks {
		task := tasks[i]
		h.wg.Add(1)
		go func(taskID string, irsTaskID int64) {
			defer h.wg.Done()
			if irsTaskID > 0 {
				h.resumeImagesRepoSyncTask(taskID, irsTaskID)
				return
			}
			h.processSyncTask(taskID)
		}(task.TaskID, task.IrsTaskID)
	}
	if len(tasks) > 0 {
		logger.Logger.Info("已接管未完成的接口同步任务", zap.Int("count", len(tasks)))
	}
}

// resumeImagesRepoSyncTask 重新订阅已创建服务端任务的事件流
func (h *SyncHandler) resumeImagesRepoSyncTask(taskID string, irsTaskID int64) {
	var task models.SyncTask
	if err := database.DB.Where("task_id = ?", taskID).First(&task).Error; err != nil {
		return
	}
	client, _, err := h.imagesRepoSyncClient()
	if err != nil {
		h.handleSyncError(taskID, err.Error())
		return
	}
	acr, _, err := h.registryCredentials(task.AcrRegistryID)
	if err != nil {
		h.handleSyncError(taskID, fmt.Sprintf("获取目标仓库配置失败: %v", err))
		return
	}

	var records []models.ImageSyncRecord
	if err := database.DB.Where("task_id = ? AND irs_task_id = ?", taskID, irsTaskID).Find(&records).Error; err != nil {
		h.handleSyncError(taskID, fmt.Sprintf("查询镜像记录失败: %v", err))
		return
	}
	state := newImagesRepoSyncTrackState(h, taskID, irsTaskID)
	state.items = make(map[uint]uint)
	for _, record := range records {
		if record.IrsItemID > 0 {
			state.items[uint(record.IrsItemID)] = record.ID
		}
	}

	timeout := time.Duration(config.AppConfig.ImagesRepoSync.TaskTimeoutMinutes) * time.Minute
	if timeout <= 0 {
		timeout = 180 * time.Minute
	}
	ctx, cancel := context.WithTimeout(h.ctx, timeout)
	defer cancel()
	h.trackImagesRepoSyncTask(ctx, taskID, irsTaskID, acr, client, state)
}

// ---------------------------------------------------------------------------
// 事件流跟踪状态：日志缓冲 + 明细状态回写
// ---------------------------------------------------------------------------

type imagesRepoSyncTrackState struct {
	h         *SyncHandler
	taskID    string
	irsTaskID int64
	items     map[uint]uint // 服务端明细 ID → 平台记录 ID

	mu        sync.Mutex
	logs      []models.SyncTaskLog
	dirty     bool
	lastFlush time.Time
}

func newImagesRepoSyncTrackState(h *SyncHandler, taskID string, irsTaskID int64) *imagesRepoSyncTrackState {
	return &imagesRepoSyncTrackState{
		h:         h,
		taskID:    taskID,
		irsTaskID: irsTaskID,
		items:     make(map[uint]uint),
		lastFlush: time.Now(),
	}
}

func (s *imagesRepoSyncTrackState) resetLogs() {
	s.mu.Lock()
	s.logs = s.logs[:0]
	s.dirty = false
	s.lastFlush = time.Now()
	s.mu.Unlock()
}

// appendLog 追加一条日志；达到批量或时间阈值时落库，保证运行中也能看到近实时日志
func (s *imagesRepoSyncTrackState) appendLog(ev services.ImagesRepoSyncEvent) {
	s.mu.Lock()
	s.logs = append(s.logs, models.SyncTaskLog{
		TaskID:    s.taskID,
		IrsTaskID: s.irsTaskID,
		Seq:       len(s.logs) + 1,
		Time:      ev.Time,
		Event:     ev.Type,
		ItemID:    int64(ev.ItemID),
		SourceRef: ev.SourceRef,
		TargetRef: ev.TargetRef,
		Message:   irsTruncate(ev.Message, irsLogMaxMessage),
	})
	s.dirty = true
	needFlush := len(s.logs)%irsLogFlushBatch == 0 || time.Since(s.lastFlush) >= irsLogFlushInterval
	s.mu.Unlock()
	if needFlush {
		s.flushLogs()
	}
}

// flushLogs 把当前缓冲整体替换写入数据库（按 task_id + irs_task_id 覆盖，重连重放后不会重复）
func (s *imagesRepoSyncTrackState) flushLogs() {
	s.mu.Lock()
	if !s.dirty || len(s.logs) == 0 {
		s.mu.Unlock()
		return
	}
	rows := make([]models.SyncTaskLog, len(s.logs))
	copy(rows, s.logs)
	s.dirty = false
	s.lastFlush = time.Now()
	s.mu.Unlock()

	err := database.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("task_id = ? AND irs_task_id = ?", s.taskID, s.irsTaskID).
			Delete(&models.SyncTaskLog{}).Error; err != nil {
			return err
		}
		for start := 0; start < len(rows); start += irsLogInsertChunk {
			end := start + irsLogInsertChunk
			if end > len(rows) {
				end = len(rows)
			}
			chunk := rows[start:end]
			if err := tx.Create(&chunk).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		logger.Logger.Warn("写入接口同步日志失败", zap.String("task_id", s.taskID), zap.Error(err))
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
	}
}

// handleEvent 处理一条服务端事件；返回 false 表示不再需要继续接收
func (s *imagesRepoSyncTrackState) handleEvent(ev services.ImagesRepoSyncEvent) bool {
	switch ev.Type {
	case services.ImagesRepoSyncEventSnapshot:
		if ev.Snapshot != nil {
			for _, item := range ev.Snapshot.Items {
				recordID, ok := s.items[item.ID]
				if !ok {
					continue
				}
				s.h.applyImagesRepoSyncItem(recordID, item)
			}
		}
	case services.ImagesRepoSyncEventItemStarted:
		s.markStarted(ev.ItemID, ev.Time)
	case services.ImagesRepoSyncEventItemProgress, services.ImagesRepoSyncEventLog:
		s.appendLog(ev)
	case services.ImagesRepoSyncEventItemSuccess, services.ImagesRepoSyncEventItemFailed:
		s.finishItem(ev)
		s.appendLog(ev)
	case services.ImagesRepoSyncEventTaskFinished:
		s.appendLog(ev)
		return false
	}
	return true
}

// markStarted 明细开始：记录置 syncing（已开始的不重复写）
func (s *imagesRepoSyncTrackState) markStarted(itemID uint, at time.Time) {
	recordID, ok := s.items[itemID]
	if !ok {
		return
	}
	startedAt := at
	if startedAt.IsZero() {
		startedAt = time.Now()
	}
	if err := database.DB.Model(&models.ImageSyncRecord{}).
		Where("id = ? AND (sync_status = ? OR started_at IS NULL)", recordID, models.SyncStatusPending).
		Updates(map[string]interface{}{
			"sync_status": models.SyncStatusSyncing,
			"started_at":  &startedAt,
		}).Error; err != nil {
		logger.Logger.Warn("更新接口同步明细开始状态失败", zap.Uint("record_id", recordID), zap.Error(err))
	}
}

// applyImagesRepoSyncItem 按快照中的明细状态回写（仅在记录仍为 pending 时推进到 syncing）。
// 快照通常先于 item_started 到达：这里一并带上服务端记录的开始时间，
// 否则记录会被推进到 syncing 却缺 started_at，最终 duration 也算不出来。
func (h *SyncHandler) applyImagesRepoSyncItem(recordID uint, item services.ImagesRepoSyncTaskItem) {
	updates := map[string]interface{}{}
	if item.TargetRef != "" {
		updates["acr_image"] = item.TargetRef
	}
	if item.Status == services.ImagesRepoSyncTaskStatusRunning {
		updates["sync_status"] = models.SyncStatusSyncing
		if item.StartedAt != nil {
			updates["started_at"] = *item.StartedAt
		}
	}
	if len(updates) == 0 {
		return
	}
	if err := database.DB.Model(&models.ImageSyncRecord{}).
		Where("id = ? AND sync_status = ?", recordID, models.SyncStatusPending).
		Updates(updates).Error; err != nil {
		logger.Logger.Warn("回写接口同步快照明细失败", zap.Uint("record_id", recordID), zap.Error(err))
	}
}

// finishItem 明细结束：按事件回写成功/失败/跳过
func (s *imagesRepoSyncTrackState) finishItem(ev services.ImagesRepoSyncEvent) {
	recordID, ok := s.items[ev.ItemID]
	if !ok {
		return
	}
	status := models.SyncStatusFailed
	errorMessage := ev.Message
	if ev.Type == services.ImagesRepoSyncEventItemSuccess {
		status = models.SyncStatusSuccess
		errorMessage = ""
	} else if strings.HasPrefix(strings.TrimSpace(ev.Message), "跳过") {
		status = models.SyncStatusSkipped
	}

	completedAt := ev.Time
	if completedAt.IsZero() {
		completedAt = time.Now()
	}
	updates := map[string]interface{}{
		"sync_status":   status,
		"completed_at":  completedAt,
		"error_message": errorMessage,
	}
	if ev.TargetRef != "" {
		updates["acr_image"] = ev.TargetRef
	}

	var record models.ImageSyncRecord
	if err := database.DB.Select("started_at").Where("id = ?", recordID).First(&record).Error; err == nil {
		updates["duration"] = imagesRepoSyncDuration(record.StartedAt, completedAt)
	}
	if err := database.DB.Model(&models.ImageSyncRecord{}).Where("id = ?", recordID).Updates(updates).Error; err != nil {
		logger.Logger.Warn("回写接口同步明细结果失败", zap.Uint("record_id", recordID), zap.Error(err))
		return
	}
	s.h.updateImagesRepoSyncProgress(s.taskID)
}

// updateImagesRepoSyncProgress 按记录状态刷新任务进度计数
func (h *SyncHandler) updateImagesRepoSyncProgress(taskID string) {
	var counts struct {
		Success int
		Failed  int
	}
	if err := database.DB.Model(&models.ImageSyncRecord{}).
		Select("SUM(CASE WHEN sync_status = 'success' THEN 1 ELSE 0 END) AS success, " +
			"SUM(CASE WHEN sync_status IN ('failed','skipped') THEN 1 ELSE 0 END) AS failed").
		Where("task_id = ?", taskID).
		Scan(&counts).Error; err != nil {
		return
	}
	database.DB.Model(&models.SyncTask{}).Where("task_id = ?", taskID).Updates(map[string]interface{}{
		"completed_images": counts.Success,
		"failed_images":    counts.Failed,
	})
}

func irsTruncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "...(已截断)"
}

// ---------------------------------------------------------------------------
// HTTP 接口：日志、引擎可用性、目标地址预览
// ---------------------------------------------------------------------------

// GetSyncLogs 获取任务日志
//
// HTTP方法: GET
// 路径: /api/v1/sync/logs/:taskId?after_id=&limit=
//
// 日志按写入顺序返回；after_id 为上一次返回的最后一条日志 ID，用于增量拉取。
func (h *SyncHandler) GetSyncLogs(c *gin.Context) {
	taskID := c.Param("taskId")
	if taskID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "任务ID不能为空"})
		return
	}

	afterID, _ := strconv.ParseInt(c.DefaultQuery("after_id", "0"), 10, 64)
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "500"))
	if limit < 1 || limit > 2000 {
		limit = 500
	}

	var logs []models.SyncTaskLog
	if err := database.DB.Where("task_id = ? AND id > ?", taskID, afterID).
		Order("id ASC").Limit(limit + 1).Find(&logs).Error; err != nil {
		logger.Logger.Error("查询同步日志失败", zap.Error(err), zap.String("task_id", taskID))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "查询同步日志失败"})
		return
	}

	hasMore := len(logs) > limit
	if hasMore {
		logs = logs[:limit]
	}
	lastID := afterID
	if len(logs) > 0 {
		lastID = logs[len(logs)-1].ID
	}

	c.JSON(http.StatusOK, gin.H{
		"status":   "success",
		"task_id":  taskID,
		"lines":    logs,
		"last_id":  lastID,
		"has_more": hasMore,
	})
}

// GetSyncEngines 获取可用的同步方式
//
// HTTP方法: GET
// 路径: /api/v1/sync/engines
func (h *SyncHandler) GetSyncEngines(c *gin.Context) {
	cfg, configured := h.imagesRepoSyncConfigured()
	c.JSON(http.StatusOK, gin.H{
		"status": "success",
		"data": gin.H{
			"github_actions": gin.H{"available": true},
			"images_repo_sync": gin.H{
				"available":        configured,
				"docker_hub_proxy": cfg.DockerHubProxy,
				"default_arch":     cfg.DefaultArch,
			},
		},
	})
}

// GetSyncTargetPreview 预览接口同步的目标镜像地址
//
// HTTP方法: GET
// 路径: /api/v1/sync/target-preview?image=&mode=&acr_registry_id=
func (h *SyncHandler) GetSyncTargetPreview(c *gin.Context) {
	image := strings.TrimSpace(c.Query("image"))
	mode := strings.TrimSpace(c.Query("mode"))
	acrRegistryID, _ := strconv.ParseUint(c.Query("acr_registry_id"), 10, 64)

	if image == "" || acrRegistryID == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "镜像地址和目标仓库不能为空"})
		return
	}
	if !models.IsValidSyncMode(mode) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "同步类型不合法"})
		return
	}

	acr, err := services.NewAcrRegistryService(database.DB, h.gitServiceFactory.GetEncryptionService()).GetByID(uint(acrRegistryID))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "目标仓库不存在"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":     "success",
		"target_ref": services.BuildImagesRepoSyncTarget(image, mode, acr.RegistryURL, acr.Namespace),
	})
}

// imagesRepoSyncTaskURL 服务端任务页面链接（用于跳转查看）
func (h *SyncHandler) imagesRepoSyncTaskURL(task models.SyncTask) string {
	if task.Engine != models.SyncEngineImagesRepoSync || task.IrsTaskID == 0 {
		return ""
	}
	cfg, ok := h.imagesRepoSyncConfigured()
	if !ok {
		return ""
	}
	return fmt.Sprintf("%s/tasks/%d", services.NormalizeImagesRepoSyncURL(cfg.BaseURL), task.IrsTaskID)
}

// imagesRepoSyncLogCount 任务已落库的日志条数
func (h *SyncHandler) imagesRepoSyncLogCount(task models.SyncTask) int64 {
	if task.Engine != models.SyncEngineImagesRepoSync {
		return 0
	}
	var count int64
	database.DB.Model(&models.SyncTaskLog{}).Where("task_id = ?", task.TaskID).Count(&count)
	return count
}
