package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"docker-image-sync-platform/internal/models"
	"docker-image-sync-platform/internal/services"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// fakeIRSClient 按脚本回放的 images-repo-sync 客户端（实现 services.ImagesRepoSyncClient）
type fakeIRSClient struct {
	mu             sync.Mutex
	cfg            services.ImagesRepoSyncConfig
	ensureInputs   []services.ImagesRepoSyncRegistryInput
	ensureID       uint
	ensureErr      error
	createReqs     []services.ImagesRepoSyncCreateTaskRequest
	created        *services.ImagesRepoSyncTask
	createErr      error
	latest         *services.ImagesRepoSyncTask
	getErr         error
	events         []services.ImagesRepoSyncEvent
	streamErrOnce  error // 第一次订阅返回该错误（模拟事件流中断），之后正常
	streamCalls    int
	onStream       func(calls int) // 每次订阅前的回调（测试用来推进服务端任务状态）
}

func (f *fakeIRSClient) TestConnection(ctx context.Context) error { return nil }

func (f *fakeIRSClient) EnsureRegistry(ctx context.Context, in services.ImagesRepoSyncRegistryInput) (uint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ensureErr != nil {
		return 0, f.ensureErr
	}
	f.ensureInputs = append(f.ensureInputs, in)
	return f.ensureID, nil
}

func (f *fakeIRSClient) CreateTask(ctx context.Context, req services.ImagesRepoSyncCreateTaskRequest) (*services.ImagesRepoSyncTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return nil, f.createErr
	}
	f.createReqs = append(f.createReqs, req)
	return f.created, nil
}

func (f *fakeIRSClient) GetTask(ctx context.Context, taskID uint) (*services.ImagesRepoSyncTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.latest, nil
}

func (f *fakeIRSClient) StreamTask(ctx context.Context, taskID uint, fn func(services.ImagesRepoSyncEvent) bool) error {
	f.mu.Lock()
	f.streamCalls++
	calls := f.streamCalls
	events := append([]services.ImagesRepoSyncEvent(nil), f.events...)
	errOnce := f.streamErrOnce
	hook := f.onStream
	f.mu.Unlock()
	if hook != nil {
		hook(calls)
	}
	if calls == 1 && errOnce != nil {
		return errOnce
	}
	for _, ev := range events {
		if !fn(ev) {
			return nil
		}
	}
	return nil
}

// irsRouter 同步相关路由 + 本次新增的三个接口
func irsRouter(h *SyncHandler) *gin.Engine {
	r := syncRouter(h)
	r.GET("/sync/engines", h.GetSyncEngines)
	r.GET("/sync/target-preview", h.GetSyncTargetPreview)
	r.GET("/sync/logs/:taskId", h.GetSyncLogs)
	return r
}

// irsWaitTerminal 轮询等待任务到达终态
func irsWaitTerminal(t *testing.T, db *gorm.DB, taskID string) models.SyncTask {
	t.Helper()
	var task models.SyncTask
	require.Eventually(t, func() bool {
		if err := db.Where("task_id = ?", taskID).First(&task).Error; err != nil {
			return false
		}
		switch task.Status {
		case models.TaskStatusCompleted, models.TaskStatusFailed, models.TaskStatusPartialSuccess:
			return true
		}
		return false
	}, 15*time.Second, 50*time.Millisecond, "任务未在规定时间内结束: %s status=%s", taskID, task.Status)
	return task
}

// irsSubmit 提交接口同步任务并返回 task_id
func irsSubmit(t *testing.T, r *gin.Engine, body string) string {
	t.Helper()
	w, m := hPerformJSON(t, r, http.MethodPost, "/sync/submit", body, nil)
	require.Equal(t, http.StatusOK, w.Code, "提交失败: %s", w.Body.String())
	taskID, _ := m["task_id"].(string)
	require.NotEmpty(t, taskID)
	return taskID
}

// irsSuccessEvents 单条明细成功的事件脚本
func irsSuccessEvents(itemID uint, targetRef string) []services.ImagesRepoSyncEvent {
	now := time.Now()
	return []services.ImagesRepoSyncEvent{
		{Type: services.ImagesRepoSyncEventItemStarted, ItemID: itemID, Time: now},
		{Type: services.ImagesRepoSyncEventItemProgress, ItemID: itemID, Message: "Getting image source signatures", Time: now},
		{Type: services.ImagesRepoSyncEventItemProgress, ItemID: itemID, Message: "Copying blob sha256:abc", Time: now},
		{Type: services.ImagesRepoSyncEventItemSuccess, ItemID: itemID, TargetRef: targetRef, Digest: "sha256:deadbeef", Time: now.Add(2 * time.Second)},
		{Type: services.ImagesRepoSyncEventTaskFinished, Time: now.Add(2 * time.Second), Finished: &services.ImagesRepoSyncFinishedData{Status: services.ImagesRepoSyncTaskStatusSuccess, Succeeded: 1}},
	}
}

// irsSingleFake 构造「单条镜像、全部成功」的假客户端
func irsSingleFake(sourceRef, targetRef string) *fakeIRSClient {
	f := &fakeIRSClient{
		cfg:      services.ImagesRepoSyncConfig{BaseURL: "http://irs.test", Username: "u", Password: "p", DockerHubProxy: "docker.1102345.xyz", DefaultArch: "all"},
		ensureID: 5,
	}
	f.created = &services.ImagesRepoSyncTask{ID: 42, Status: services.ImagesRepoSyncTaskStatusRunning, Total: 1, Items: []services.ImagesRepoSyncTaskItem{
		{ID: 1, SourceRef: sourceRef, TargetRef: targetRef, Status: services.ImagesRepoSyncTaskStatusRunning},
	}}
	f.latest = &services.ImagesRepoSyncTask{ID: 42, Status: services.ImagesRepoSyncTaskStatusSuccess, Succeeded: 1, Items: []services.ImagesRepoSyncTaskItem{
		{ID: 1, SourceRef: sourceRef, TargetRef: targetRef, Status: services.ImagesRepoSyncTaskStatusSuccess, Digest: "sha256:deadbeef"},
	}}
	f.events = irsSuccessEvents(1, targetRef)
	return f
}

func TestSyncHandler_ImagesRepoSync_SingleSuccess(t *testing.T) {
	h, db := syncSetup(t)
	acrID := hSeedAcrRegistry(t, db, "127.0.0.1:1", "lpx03", true)
	const sourceRef, targetRef = "docker.1102345.xyz/library/nginx:1.25", "127.0.0.1:1/lpx03/nginx:1.25"
	fake := irsSingleFake(sourceRef, targetRef)
	h.SetImagesRepoSyncClientFactory(func() (services.ImagesRepoSyncClient, services.ImagesRepoSyncConfig, error) {
		return fake, fake.cfg, nil
	})
	r := irsRouter(h)

	taskID := irsSubmit(t, r, fmt.Sprintf(`{"images":["nginx:1.25"],"engine":"images_repo_sync","sync_mode":"flat","architecture":"all","acr_registry_id":%d}`, acrID))
	task := irsWaitTerminal(t, db, taskID)

	// 任务与记录终态
	assert.Equal(t, models.TaskStatusCompleted, task.Status)
	assert.Equal(t, int64(42), task.IrsTaskID)
	assert.Equal(t, models.SyncEngineImagesRepoSync, task.Engine)
	assert.Equal(t, models.SyncModeFlat, task.SyncMode)
	assert.Equal(t, "all", task.Arch)
	assert.Equal(t, 1, task.CompletedImages)
	assert.Equal(t, 100.0, task.Progress)

	var record models.ImageSyncRecord
	require.NoError(t, db.Where("task_id = ?", taskID).First(&record).Error)
	assert.Equal(t, models.SyncStatusSuccess, record.SyncStatus)
	assert.Equal(t, targetRef, record.ACRImage)
	assert.Equal(t, models.SyncEngineImagesRepoSync, record.Engine)
	assert.Equal(t, models.SyncModeFlat, record.SyncMode)
	assert.Equal(t, int64(42), record.IrsTaskID)
	assert.Equal(t, int64(1), record.IrsItemID)
	assert.Equal(t, "nginx", record.OriginalImage) // 用户填写的是原始地址，未被代理域名污染
	assert.Equal(t, "1.25", record.Tag)

	// 提交给服务端的参数
	require.Len(t, fake.ensureInputs, 1)
	assert.Equal(t, "disp-lpx03", fake.ensureInputs[0].Name)
	assert.Equal(t, "127.0.0.1:1", fake.ensureInputs[0].Host)
	assert.Equal(t, "acr", fake.ensureInputs[0].Type)
	require.Len(t, fake.createReqs, 1)
	assert.Equal(t, []uint{5}, fake.createReqs[0].TargetRegistryIDs)
	assert.Equal(t, models.SyncModeFlat, fake.createReqs[0].Mode)
	assert.Equal(t, "lpx03", fake.createReqs[0].TargetProject)
	assert.Equal(t, "all", fake.createReqs[0].Arch)
	assert.Equal(t, []string{sourceRef}, fake.createReqs[0].Refs) // Docker Hub 源已改写为代理域名

	// 日志落库：2 条 progress + item_success + task_finished
	var logCount int64
	require.NoError(t, db.Model(&models.SyncTaskLog{}).Where("task_id = ?", taskID).Count(&logCount).Error)
	assert.Equal(t, int64(4), logCount)

	// 状态接口带出引擎信息
	w, m := hPerformJSON(t, r, http.MethodGet, "/sync/status/"+taskID, "", nil)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, models.SyncEngineImagesRepoSync, m["engine"])
	assert.Equal(t, models.SyncModeFlat, m["sync_mode"])
	assert.Equal(t, float64(42), m["irs_task_id"])
	assert.Equal(t, float64(4), m["log_count"])
	// 未配置服务地址时没有跳转链接
	assert.Equal(t, "", m["irs_task_url"])
}

func TestSyncHandler_ImagesRepoSync_ReplaceHost_OmitsProject(t *testing.T) {
	h, db := syncSetup(t)
	acrID := hSeedAcrRegistry(t, db, "127.0.0.1:1", "lpx03", true)
	const sourceRef, targetRef = "docker.1102345.xyz/library/nginx:latest", "127.0.0.1:1/library/nginx:latest"
	fake := irsSingleFake(sourceRef, targetRef)
	h.SetImagesRepoSyncClientFactory(func() (services.ImagesRepoSyncClient, services.ImagesRepoSyncConfig, error) {
		return fake, fake.cfg, nil
	})

	taskID := irsSubmit(t, irsRouter(h), fmt.Sprintf(`{"images":["nginx"],"engine":"irs","sync_mode":"replace_host","acr_registry_id":%d}`, acrID))
	task := irsWaitTerminal(t, db, taskID)
	require.Equal(t, models.TaskStatusCompleted, task.Status, "error_message=%s", task.ErrorMessage)

	require.Len(t, fake.createReqs, 1)
	assert.Equal(t, models.SyncModeReplaceHost, fake.createReqs[0].Mode)
	assert.Equal(t, "", fake.createReqs[0].TargetProject) // 仅替换仓库地址：不传项目
	assert.Equal(t, []string{"docker.1102345.xyz/library/nginx:latest"}, fake.createReqs[0].Refs)
	// 未指定架构时沿用配置的默认架构
	assert.Equal(t, "all", fake.createReqs[0].Arch)
}

func TestSyncHandler_ImagesRepoSync_CreateFailure(t *testing.T) {
	h, db := syncSetup(t)
	acrID := hSeedAcrRegistry(t, db, "127.0.0.1:1", "lpx03", true)
	fake := &fakeIRSClient{
		cfg:       services.ImagesRepoSyncConfig{BaseURL: "http://irs.test", Username: "u", Password: "p"},
		ensureID:  5,
		createErr: errors.New("解析镜像 \"x\" 失败: 未知模式"),
	}
	h.SetImagesRepoSyncClientFactory(func() (services.ImagesRepoSyncClient, services.ImagesRepoSyncConfig, error) {
		return fake, fake.cfg, nil
	})

	taskID := irsSubmit(t, irsRouter(h), fmt.Sprintf(`{"images":["nginx:1.25"],"engine":"images_repo_sync","sync_mode":"flat","acr_registry_id":%d}`, acrID))
	task := irsWaitTerminal(t, db, taskID)
	assert.Equal(t, models.TaskStatusFailed, task.Status)
	assert.Contains(t, task.ErrorMessage, "创建接口同步任务失败")

	var record models.ImageSyncRecord
	require.NoError(t, db.Where("task_id = ?", taskID).First(&record).Error)
	assert.Equal(t, models.SyncStatusFailed, record.SyncStatus)
	assert.Contains(t, record.ErrorMessage, "创建接口同步任务失败")
}

func TestSyncHandler_ImagesRepoSync_NotConfigured(t *testing.T) {
	h, db := syncSetup(t) // 不注入客户端工厂，且数据库中没有接口同步配置
	acrID := hSeedAcrRegistry(t, db, "127.0.0.1:1", "lpx03", true)

	taskID := irsSubmit(t, irsRouter(h), fmt.Sprintf(`{"images":["nginx:1.25"],"engine":"images_repo_sync","sync_mode":"flat","acr_registry_id":%d}`, acrID))
	task := irsWaitTerminal(t, db, taskID)
	assert.Equal(t, models.TaskStatusFailed, task.Status)
	assert.Contains(t, task.ErrorMessage, "接口同步服务未配置")
}

func TestSyncHandler_ImagesRepoSync_ItemFailed(t *testing.T) {
	h, db := syncSetup(t)
	acrID := hSeedAcrRegistry(t, db, "127.0.0.1:1", "lpx03", true)
	const sourceRef, targetRef = "docker.1102345.xyz/library/nginx:9.99", "127.0.0.1:1/lpx03/nginx:9.99"
	now := time.Now()
	fake := &fakeIRSClient{
		cfg:      services.ImagesRepoSyncConfig{BaseURL: "http://irs.test", Username: "u", Password: "p", DockerHubProxy: "docker.1102345.xyz"},
		ensureID: 5,
		created: &services.ImagesRepoSyncTask{ID: 42, Status: services.ImagesRepoSyncTaskStatusRunning, Total: 1, Items: []services.ImagesRepoSyncTaskItem{
			{ID: 1, SourceRef: sourceRef, TargetRef: targetRef, Status: services.ImagesRepoSyncTaskStatusPending},
		}},
		latest: &services.ImagesRepoSyncTask{ID: 42, Status: services.ImagesRepoSyncTaskStatusFailed, Failed: 1, Error: "1 条镜像同步失败", Items: []services.ImagesRepoSyncTaskItem{
			{ID: 1, SourceRef: sourceRef, TargetRef: targetRef, Status: services.ImagesRepoSyncTaskStatusFailed, Error: "manifest unknown"},
		}},
		events: []services.ImagesRepoSyncEvent{
			{Type: services.ImagesRepoSyncEventItemStarted, ItemID: 1, Time: now},
			{Type: services.ImagesRepoSyncEventItemFailed, ItemID: 1, Message: "manifest unknown", TargetRef: targetRef, Time: now},
			{Type: services.ImagesRepoSyncEventTaskFinished, Time: now, Finished: &services.ImagesRepoSyncFinishedData{Status: services.ImagesRepoSyncTaskStatusFailed, Failed: 1}},
		},
	}
	h.SetImagesRepoSyncClientFactory(func() (services.ImagesRepoSyncClient, services.ImagesRepoSyncConfig, error) {
		return fake, fake.cfg, nil
	})

	taskID := irsSubmit(t, irsRouter(h), fmt.Sprintf(`{"images":["nginx:9.99"],"engine":"images_repo_sync","sync_mode":"flat","acr_registry_id":%d}`, acrID))
	task := irsWaitTerminal(t, db, taskID)
	assert.Equal(t, models.TaskStatusFailed, task.Status)
	assert.Equal(t, "1 条镜像同步失败", task.ErrorMessage)
	assert.Equal(t, 1, task.FailedImages)

	var record models.ImageSyncRecord
	require.NoError(t, db.Where("task_id = ?", taskID).First(&record).Error)
	assert.Equal(t, models.SyncStatusFailed, record.SyncStatus)
	assert.Equal(t, "manifest unknown", record.ErrorMessage)
	assert.Equal(t, targetRef, record.ACRImage)
}

func TestSyncHandler_ImagesRepoSync_ReconnectsAfterStreamError(t *testing.T) {
	h, db := syncSetup(t)
	acrID := hSeedAcrRegistry(t, db, "127.0.0.1:1", "lpx03", true)
	const sourceRef, targetRef = "docker.1102345.xyz/library/nginx:1.25", "127.0.0.1:1/lpx03/nginx:1.25"
	fake := irsSingleFake(sourceRef, targetRef)
	fake.streamErrOnce = io.ErrUnexpectedEOF
	// 事件流中断时服务端任务仍在运行；第二次订阅成功后才结束
	running := *fake.latest
	running.Status = services.ImagesRepoSyncTaskStatusRunning
	running.Items[0].Status = services.ImagesRepoSyncTaskStatusRunning
	fake.latest = &running
	fake.onStream = func(calls int) {
		if calls >= 2 {
			done := running
			done.Status = services.ImagesRepoSyncTaskStatusSuccess
			done.Items[0].Status = services.ImagesRepoSyncTaskStatusSuccess
			fake.latest = &done
		}
	}
	h.SetImagesRepoSyncClientFactory(func() (services.ImagesRepoSyncClient, services.ImagesRepoSyncConfig, error) {
		return fake, fake.cfg, nil
	})

	taskID := irsSubmit(t, irsRouter(h), fmt.Sprintf(`{"images":["nginx:1.25"],"engine":"images_repo_sync","sync_mode":"flat","acr_registry_id":%d}`, acrID))
	task := irsWaitTerminal(t, db, taskID)
	assert.Equal(t, models.TaskStatusCompleted, task.Status)
	assert.GreaterOrEqual(t, fake.streamCalls, 2)

	// 重连后服务端重放历史事件，日志不能重复
	var logCount int64
	require.NoError(t, db.Model(&models.SyncTaskLog{}).Where("task_id = ?", taskID).Count(&logCount).Error)
	assert.Equal(t, int64(4), logCount)
}

func TestSyncHandler_ImagesRepoSync_BatchSuccess(t *testing.T) {
	h, db := syncSetup(t)
	acrID := hSeedAcrRegistry(t, db, "127.0.0.1:1", "lpx03", true)
	fake := &fakeIRSClient{
		cfg:      services.ImagesRepoSyncConfig{BaseURL: "http://irs.test", Username: "u", Password: "p", DockerHubProxy: "docker.1102345.xyz", DefaultArch: "amd64"},
		ensureID: 9,
	}
	fake.created = &services.ImagesRepoSyncTask{ID: 77, Status: services.ImagesRepoSyncTaskStatusPending, Total: 2, Items: []services.ImagesRepoSyncTaskItem{
		{ID: 1, SourceRef: "docker.1102345.xyz/library/nginx:1.25", TargetRef: "127.0.0.1:1/lpx03/library/nginx:1.25"},
		{ID: 2, SourceRef: "docker.1102345.xyz/bitnami/redis:7.0", TargetRef: "127.0.0.1:1/lpx03/bitnami/redis:7.0"},
	}}
	fake.latest = &services.ImagesRepoSyncTask{ID: 77, Status: services.ImagesRepoSyncTaskStatusSuccess, Succeeded: 2, Items: []services.ImagesRepoSyncTaskItem{
		{ID: 1, SourceRef: "docker.1102345.xyz/library/nginx:1.25", TargetRef: "127.0.0.1:1/lpx03/library/nginx:1.25", Status: services.ImagesRepoSyncTaskStatusSuccess},
		{ID: 2, SourceRef: "docker.1102345.xyz/bitnami/redis:7.0", TargetRef: "127.0.0.1:1/lpx03/bitnami/redis:7.0", Status: services.ImagesRepoSyncTaskStatusSuccess},
	}}
	now := time.Now()
	fake.events = []services.ImagesRepoSyncEvent{
		{Type: services.ImagesRepoSyncEventItemStarted, ItemID: 1, Time: now},
		{Type: services.ImagesRepoSyncEventItemSuccess, ItemID: 1, TargetRef: "127.0.0.1:1/lpx03/library/nginx:1.25", Time: now},
		{Type: services.ImagesRepoSyncEventItemStarted, ItemID: 2, Time: now},
		{Type: services.ImagesRepoSyncEventItemSuccess, ItemID: 2, TargetRef: "127.0.0.1:1/lpx03/bitnami/redis:7.0", Time: now},
		{Type: services.ImagesRepoSyncEventTaskFinished, Time: now, Finished: &services.ImagesRepoSyncFinishedData{Status: services.ImagesRepoSyncTaskStatusSuccess, Succeeded: 2}},
	}
	h.SetImagesRepoSyncClientFactory(func() (services.ImagesRepoSyncClient, services.ImagesRepoSyncConfig, error) {
		return fake, fake.cfg, nil
	})

	body := fmt.Sprintf(`{"images":[{"source_image":"nginx:1.25"},{"source_image":"bitnami/redis:7.0"}],"engine":"images_repo_sync","sync_mode":"preserve_path","acr_registry_id":%d}`, acrID)
	w, m := hPerformJSON(t, irsRouter(h), http.MethodPost, "/sync/batch", body, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	taskID, _ := m["task_id"].(string)
	require.NotEmpty(t, taskID)

	task := irsWaitTerminal(t, db, taskID)
	assert.Equal(t, models.TaskStatusCompleted, task.Status)
	assert.Equal(t, 2, task.CompletedImages)
	assert.Equal(t, models.SyncModePreservePath, task.SyncMode)

	var records []models.ImageSyncRecord
	require.NoError(t, db.Where("task_id = ?", taskID).Order("input_order ASC").Find(&records).Error)
	require.Len(t, records, 2)
	for _, rec := range records {
		assert.Equal(t, models.SyncStatusSuccess, rec.SyncStatus)
		assert.Equal(t, models.SyncEngineImagesRepoSync, rec.Engine)
		assert.Equal(t, acrID, rec.AcrRegistryID) // 接口同步不做归属自动解析，全部指向指定仓库
	}
	assert.Equal(t, "127.0.0.1:1/lpx03/library/nginx:1.25", records[0].ACRImage)
	assert.Equal(t, "127.0.0.1:1/lpx03/bitnami/redis:7.0", records[1].ACRImage)

	require.Len(t, fake.createReqs, 1)
	assert.Equal(t, []string{"docker.1102345.xyz/library/nginx:1.25", "docker.1102345.xyz/bitnami/redis:7.0"}, fake.createReqs[0].Refs)
	assert.Equal(t, models.SyncModePreservePath, fake.createReqs[0].Mode)
	assert.Equal(t, "amd64", fake.createReqs[0].Arch)
}

func TestSyncHandler_ImagesRepoSync_Validation(t *testing.T) {
	h, db := syncSetup(t)
	acrID := hSeedAcrRegistry(t, db, "127.0.0.1:1", "lpx03", true)
	r := irsRouter(h)

	cases := []struct {
		name, method, path, body, wantErr string
	}{
		{"缺少目标仓库", "POST", "/sync/submit", `{"images":["nginx:1.25"],"engine":"images_repo_sync","sync_mode":"flat"}`, "接口同步必须指定目标仓库"},
		{"同步类型缺失", "POST", "/sync/submit", fmt.Sprintf(`{"images":["nginx:1.25"],"engine":"images_repo_sync","acr_registry_id":%d}`, acrID), "同步类型必须是"},
		{"同步类型非法", "POST", "/sync/submit", fmt.Sprintf(`{"images":["nginx:1.25"],"engine":"images_repo_sync","sync_mode":"whatever","acr_registry_id":%d}`, acrID), "同步类型必须是"},
		{"架构非法", "POST", "/sync/submit", fmt.Sprintf(`{"images":["nginx:1.25"],"engine":"images_repo_sync","sync_mode":"flat","architecture":"riscv","acr_registry_id":%d}`, acrID), "架构只能是"},
		{"同步方式非法", "POST", "/sync/submit", `{"images":["nginx:1.25"],"engine":"magic"}`, "不支持的同步方式"},
		{"GitHub 方式不能带同步类型", "POST", "/sync/submit", `{"images":["nginx:1.25"],"sync_mode":"flat"}`, "同步类型仅适用于接口同步"},
		{"批量缺少目标仓库", "POST", "/sync/batch", `{"images":[{"source_image":"nginx:1.25"}],"engine":"images_repo_sync","sync_mode":"flat"}`, "接口同步必须指定目标仓库"},
		{"批量改 tag", "POST", "/sync/batch", fmt.Sprintf(`{"images":[{"source_image":"nginx:1.25","target_tag":"latest"}],"engine":"images_repo_sync","sync_mode":"flat","acr_registry_id":%d}`, acrID), "不支持修改标签"},
		{"批量架构不一致", "POST", "/sync/batch", fmt.Sprintf(`{"images":[{"source_image":"nginx:1.25","architecture":"amd64"},{"source_image":"redis:7","architecture":"arm64"}],"engine":"images_repo_sync","sync_mode":"flat","acr_registry_id":%d}`, acrID), "统一的架构"},
		{"模拟同步不支持接口同步", "POST", "/sync/batch/mock", fmt.Sprintf(`{"images":[{"source_image":"nginx:1.25"}],"engine":"images_repo_sync","sync_mode":"flat","acr_registry_id":%d}`, acrID), "模拟同步不支持接口同步方式"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w, m := hPerformJSON(t, r, c.method, c.path, c.body, nil)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			assert.Contains(t, m["error"], c.wantErr)
		})
	}

	// 合法边界：批量 target_tag 与源 tag 一致、逐条架构一致 → 通过校验并进入执行
	fake := &fakeIRSClient{cfg: services.ImagesRepoSyncConfig{BaseURL: "http://irs.test", Username: "u", Password: "p"}, ensureErr: errors.New("stop here")}
	h.SetImagesRepoSyncClientFactory(func() (services.ImagesRepoSyncClient, services.ImagesRepoSyncConfig, error) {
		return fake, fake.cfg, nil
	})
	// 前端约定：源地址不带 tag、target_tag 选取源 tag（redis + 7）同样合法
	body := fmt.Sprintf(`{"images":[{"source_image":"nginx:1.25","target_tag":"1.25","architecture":"arm64"},{"source_image":"redis","target_tag":"7","architecture":"arm64"}],"engine":"images_repo_sync","sync_mode":"flat","acr_registry_id":%d}`, acrID)
	w, m := hPerformJSON(t, r, http.MethodPost, "/sync/batch", body, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	taskID, _ := m["task_id"].(string)
	task := irsWaitTerminal(t, db, taskID)
	assert.Equal(t, "arm64", task.Arch)
	assert.Equal(t, models.TaskStatusFailed, task.Status) // 假客户端在登记仓库处报错
}

func TestSyncHandler_ImagesRepoSync_RetryCreatesNewRemoteTask(t *testing.T) {
	h, db := syncSetup(t)
	acrID := hSeedAcrRegistry(t, db, "127.0.0.1:1", "lpx03", true)
	const sourceRef, targetRef = "docker.1102345.xyz/library/nginx:1.25", "127.0.0.1:1/lpx03/nginx:1.25"
	fake := irsSingleFake(sourceRef, targetRef)
	fake.createErr = errors.New("服务端开小差")
	h.SetImagesRepoSyncClientFactory(func() (services.ImagesRepoSyncClient, services.ImagesRepoSyncConfig, error) {
		return fake, fake.cfg, nil
	})
	r := irsRouter(h)

	taskID := irsSubmit(t, r, fmt.Sprintf(`{"images":["nginx:1.25"],"engine":"images_repo_sync","sync_mode":"flat","acr_registry_id":%d}`, acrID))
	irsWaitTerminal(t, db, taskID)

	var record models.ImageSyncRecord
	require.NoError(t, db.Where("task_id = ?", taskID).First(&record).Error)
	require.Equal(t, models.SyncStatusFailed, record.SyncStatus)

	// 服务端恢复后点重试：记录重置为 pending 并为它新建一个服务端任务
	fake.mu.Lock()
	fake.createErr = nil
	fake.mu.Unlock()
	w, m := hPerformJSON(t, r, http.MethodPost, fmt.Sprintf("/images/%d/retry", record.ID), "", nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, m["message"], "重试")

	task := irsWaitTerminal(t, db, taskID)
	// 重试前任务已 failed，轮询会立即返回；等到记录变为 success 为止
	require.Eventually(t, func() bool {
		db.Where("task_id = ?", taskID).First(&task)
		db.Where("id = ?", record.ID).First(&record)
		return task.Status == models.TaskStatusCompleted && record.SyncStatus == models.SyncStatusSuccess
	}, 15*time.Second, 50*time.Millisecond)

	fake.mu.Lock()
	assert.Len(t, fake.createReqs, 1)
	fake.mu.Unlock()
	assert.Equal(t, targetRef, record.ACRImage)
}

func TestSyncHandler_ImagesRepoSync_ResumeAfterRestart(t *testing.T) {
	h, db := syncSetup(t)
	acrID := hSeedAcrRegistry(t, db, "127.0.0.1:1", "lpx03", true)
	const sourceRef, targetRef = "docker.1102345.xyz/library/nginx:1.25", "127.0.0.1:1/lpx03/nginx:1.25"

	// 模拟重启前的状态：任务 running、服务端任务 ID 已保存、记录 syncing
	task := &models.SyncTask{TaskID: "resume-task", Status: models.TaskStatusRunning, AcrRegistryID: acrID,
		Engine: models.SyncEngineImagesRepoSync, SyncMode: models.SyncModeFlat, IrsTaskID: 42, TotalImages: 1, MaxConcurrent: 1}
	require.NoError(t, db.Create(task).Error)
	hSeedSyncRecord(t, db, &models.ImageSyncRecord{TaskID: "resume-task", OriginalImage: "nginx", Tag: "1.25", AcrRegistryID: acrID,
		SyncStatus: models.SyncStatusSyncing, Engine: models.SyncEngineImagesRepoSync, IrsTaskID: 42, IrsItemID: 1})

	fake := irsSingleFake(sourceRef, targetRef)
	fake.events = []services.ImagesRepoSyncEvent{ // 重连后只需收到结果与结束事件
		{Type: services.ImagesRepoSyncEventItemSuccess, ItemID: 1, TargetRef: targetRef, Time: time.Now()},
		{Type: services.ImagesRepoSyncEventTaskFinished, Time: time.Now(), Finished: &services.ImagesRepoSyncFinishedData{Status: services.ImagesRepoSyncTaskStatusSuccess, Succeeded: 1}},
	}
	h.SetImagesRepoSyncClientFactory(func() (services.ImagesRepoSyncClient, services.ImagesRepoSyncConfig, error) {
		return fake, fake.cfg, nil
	})

	h.ResumeImagesRepoSyncTasks()
	done := irsWaitTerminal(t, db, "resume-task")
	assert.Equal(t, models.TaskStatusCompleted, done.Status)

	var record models.ImageSyncRecord
	require.NoError(t, db.Where("task_id = ?", "resume-task").First(&record).Error)
	assert.Equal(t, models.SyncStatusSuccess, record.SyncStatus)
	assert.Equal(t, targetRef, record.ACRImage)

	// 已有服务端任务 ID 的任务不会重复创建服务端任务
	fake.mu.Lock()
	assert.Empty(t, fake.createReqs)
	fake.mu.Unlock()
}

func TestSyncHandler_ImagesRepoSync_ResumeRemoteTaskMissing(t *testing.T) {
	h, db := syncSetup(t)
	acrID := hSeedAcrRegistry(t, db, "127.0.0.1:1", "lpx03", true)
	task := &models.SyncTask{TaskID: "gone-task", Status: models.TaskStatusRunning, AcrRegistryID: acrID,
		Engine: models.SyncEngineImagesRepoSync, SyncMode: models.SyncModeFlat, IrsTaskID: 404}
	require.NoError(t, db.Create(task).Error)
	hSeedSyncRecord(t, db, &models.ImageSyncRecord{TaskID: "gone-task", OriginalImage: "nginx", Tag: "1.25", AcrRegistryID: acrID,
		SyncStatus: models.SyncStatusSyncing, IrsTaskID: 404, IrsItemID: 1})

	fake := &fakeIRSClient{cfg: services.ImagesRepoSyncConfig{BaseURL: "http://irs.test", Username: "u", Password: "p"},
		getErr: &services.ImagesRepoSyncAPIError{Status: http.StatusNotFound, Message: "任务不存在"}}
	h.SetImagesRepoSyncClientFactory(func() (services.ImagesRepoSyncClient, services.ImagesRepoSyncConfig, error) {
		return fake, fake.cfg, nil
	})

	h.ResumeImagesRepoSyncTasks()
	done := irsWaitTerminal(t, db, "gone-task")
	assert.Equal(t, models.TaskStatusFailed, done.Status)
	assert.Contains(t, done.ErrorMessage, "不存在")
}

func TestSyncHandler_ImagesRepoSync_LogsPaging(t *testing.T) {
	h, db := syncSetup(t)
	logs := []models.SyncTaskLog{}
	for i := 1; i <= 3; i++ {
		logs = append(logs, models.SyncTaskLog{TaskID: "log-task", IrsTaskID: 42, Seq: i, Event: services.ImagesRepoSyncEventItemProgress, Message: fmt.Sprintf("line %d", i)})
	}
	require.NoError(t, db.Create(&logs).Error)
	r := irsRouter(h)

	// 默认全量
	w, m := hPerformJSON(t, r, http.MethodGet, "/sync/logs/log-task", "", nil)
	require.Equal(t, http.StatusOK, w.Code)
	lines, _ := m["lines"].([]any)
	assert.Len(t, lines, 3)
	assert.Equal(t, false, m["has_more"])

	// 按 limit 分页 + after_id 增量
	w, m = hPerformJSON(t, r, http.MethodGet, "/sync/logs/log-task?limit=2", "", nil)
	lines, _ = m["lines"].([]any)
	assert.Len(t, lines, 2)
	assert.Equal(t, true, m["has_more"])
	lastID, _ := m["last_id"].(float64)
	assert.Greater(t, lastID, float64(0))

	w, m = hPerformJSON(t, r, http.MethodGet, fmt.Sprintf("/sync/logs/log-task?after_id=%d", int64(lastID)), "", nil)
	lines, _ = m["lines"].([]any)
	assert.Len(t, lines, 1)
	assert.Equal(t, false, m["has_more"])

	// GitHub Actions 任务没有日志，返回空列表
	w, m = hPerformJSON(t, r, http.MethodGet, "/sync/logs/no-such-task", "", nil)
	require.Equal(t, http.StatusOK, w.Code)
	lines, _ = m["lines"].([]any)
	assert.Empty(t, lines)

	w = hPerform(t, r, http.MethodGet, "/sync/logs/", "", nil)
	assert.Equal(t, http.StatusNotFound, w.Code) // 路由不匹配
}

func TestSyncHandler_ImagesRepoSync_EnginesAndPreview(t *testing.T) {
	h, db := syncSetup(t)
	acrID := hSeedAcrRegistry(t, db, "registry.example.com", "lpx03", true)
	r := irsRouter(h)

	// 未配置：接口同步不可用
	_, m := hPerformJSON(t, r, http.MethodGet, "/sync/engines", "", nil)
	data, _ := m["data"].(map[string]any)
	irs, _ := data["images_repo_sync"].(map[string]any)
	assert.Equal(t, false, irs["available"])
	gh, _ := data["github_actions"].(map[string]any)
	assert.Equal(t, true, gh["available"])

	// 目标地址预览：三种模式
	preview := func(mode string) string {
		_, m := hPerformJSON(t, r, http.MethodGet, "/sync/target-preview?"+url.Values{
			"image": {"nginx:1.25"}, "mode": {mode}, "acr_registry_id": {fmt.Sprint(acrID)},
		}.Encode(), "", nil)
		ref, _ := m["target_ref"].(string)
		return ref
	}
	assert.Equal(t, "registry.example.com/lpx03/nginx:1.25", preview("flat"))
	assert.Equal(t, "registry.example.com/lpx03/library/nginx:1.25", preview("preserve_path"))
	assert.Equal(t, "registry.example.com/library/nginx:1.25", preview("replace_host"))

	w, _ := hPerformJSON(t, r, http.MethodGet, "/sync/target-preview?image=nginx&mode=bad&acr_registry_id=1", "", nil)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	w, _ = hPerformJSON(t, r, http.MethodGet, "/sync/target-preview?image=nginx&mode=flat&acr_registry_id=99999", "", nil)
	assert.Equal(t, http.StatusNotFound, w.Code)

	// 配置保存后：接口同步可用，并带出代理域名；状态接口给出服务端任务链接
	cs := services.NewConfigService(db, h.gitServiceFactory.GetEncryptionService(), hNewLogrus())
	require.NoError(t, cs.SetImagesRepoSyncConfig(services.ImagesRepoSyncConfig{
		BaseURL: "192.168.0.15:8081", Username: "admin", Password: "secret", DockerHubProxy: "docker.1102345.xyz",
	}))
	_, m = hPerformJSON(t, r, http.MethodGet, "/sync/engines", "", nil)
	data, _ = m["data"].(map[string]any)
	irs, _ = data["images_repo_sync"].(map[string]any)
	assert.Equal(t, true, irs["available"])
	assert.Equal(t, "docker.1102345.xyz", irs["docker_hub_proxy"])
	assert.Equal(t, services.ImagesRepoSyncDefaultArch, irs["default_arch"])

	task := &models.SyncTask{TaskID: "link-task", Status: models.TaskStatusCompleted, Engine: models.SyncEngineImagesRepoSync, IrsTaskID: 42, TotalImages: 1}
	require.NoError(t, db.Create(task).Error)
	_, m = hPerformJSON(t, r, http.MethodGet, "/sync/status/link-task", "", nil)
	assert.Equal(t, "http://192.168.0.15:8081/tasks/42", m["irs_task_url"])
}

// ---------------------------------------------------------------------------
// 系统配置 → 接口同步服务
// ---------------------------------------------------------------------------

func irsConfigRouter(t *testing.T, db *gorm.DB) (*gin.Engine, *services.ConfigService) {
	t.Helper()
	factory := services.NewGitServiceFactory(hNewEncSvc(t))
	cs := services.NewConfigService(db, factory.GetEncryptionService(), hNewLogrus())
	hc := NewConfigHandler(factory, cs)
	r := hNewEngine()
	r.GET("/config/images-repo-sync", hc.GetImagesRepoSyncConfig)
	r.PUT("/config/images-repo-sync", hc.UpdateImagesRepoSyncConfig)
	r.POST("/config/images-repo-sync/test", hc.TestImagesRepoSyncConnection)
	return r, cs
}

func TestConfigHandler_ImagesRepoSyncConfig(t *testing.T) {
	db := newTestDB(t)
	withGlobalDB(t, db)
	r, cs := irsConfigRouter(t, db)

	// 初始为空、未配置
	_, m := hPerformJSON(t, r, http.MethodGet, "/config/images-repo-sync", "", nil)
	data, _ := m["data"].(map[string]any)
	assert.Equal(t, false, data["configured"])
	assert.Equal(t, services.ImagesRepoSyncDefaultArch, data["default_arch"])

	// 缺少必填项
	w, m := hPerformJSON(t, r, http.MethodPut, "/config/images-repo-sync", `{"base_url":"http://192.168.0.15:8081"}`, nil)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, m["message"], "不能为空")
	w, _ = hPerformJSON(t, r, http.MethodPut, "/config/images-repo-sync", `{"base_url":"x","username":"u","password":"p","default_arch":"riscv"}`, nil)
	assert.Equal(t, http.StatusBadRequest, w.Code)

	// 保存成功；回显时密码以 *** 占位
	w, _ = hPerformJSON(t, r, http.MethodPut, "/config/images-repo-sync",
		`{"base_url":" http://192.168.0.15:8081 ","username":"admin","password":"secret","docker_hub_proxy":"docker.1102345.xyz","default_arch":"amd64"}`, nil)
	require.Equal(t, http.StatusOK, w.Code)
	_, m = hPerformJSON(t, r, http.MethodGet, "/config/images-repo-sync", "", nil)
	data, _ = m["data"].(map[string]any)
	assert.Equal(t, "http://192.168.0.15:8081", data["base_url"])
	assert.Equal(t, "admin", data["username"])
	assert.Equal(t, "***", data["password"])
	assert.Equal(t, "docker.1102345.xyz", data["docker_hub_proxy"])
	assert.Equal(t, "amd64", data["default_arch"])
	assert.Equal(t, true, data["configured"])
	assert.Equal(t, "secret", cs.GetImagesRepoSyncConfig().Password) // 库中为真实密码（加密存储）

	// 再次保存时密码提交 *** ：保留旧密码
	w, _ = hPerformJSON(t, r, http.MethodPut, "/config/images-repo-sync",
		`{"base_url":"http://192.168.0.15:8081","username":"admin","password":"***","docker_hub_proxy":""}`, nil)
	require.Equal(t, http.StatusOK, w.Code)
	got := cs.GetImagesRepoSyncConfig()
	assert.Equal(t, "secret", got.Password)
	assert.Equal(t, "", got.DockerHubProxy)
	assert.Equal(t, services.ImagesRepoSyncDefaultArch, got.DefaultArch) // 未传时回落默认架构
}

func TestConfigHandler_ImagesRepoSyncTestConnection(t *testing.T) {
	db := newTestDB(t)
	withGlobalDB(t, db)
	r, _ := irsConfigRouter(t, db)

	// 模拟 images-repo-sync：健康检查 + 登录
	mux := http.NewServeMux()
	mux.HandleFunc("/api/healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/api/auth/login", func(w http.ResponseWriter, req *http.Request) {
		var body struct{ Username, Password string }
		_ = json.NewDecoder(req.Body).Decode(&body)
		if body.Username != "admin" || body.Password != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"用户名或密码错误"}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"token":"t","expires_at":"x"}}`))
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	ok := fmt.Sprintf(`{"base_url":%q,"username":"admin","password":"secret"}`, ts.URL)
	w, m := hPerformJSON(t, r, http.MethodPost, "/config/images-repo-sync/test", ok, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "success", m["status"])

	// 密码错误 → 失败并带原因
	bad := fmt.Sprintf(`{"base_url":%q,"username":"admin","password":"wrong"}`, ts.URL)
	w, m = hPerformJSON(t, r, http.MethodPost, "/config/images-repo-sync/test", bad, nil)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, m["error"], "用户名或密码错误")

	// 服务不可达
	w, m = hPerformJSON(t, r, http.MethodPost, "/config/images-repo-sync/test", `{"base_url":"http://127.0.0.1:1","username":"a","password":"b"}`, nil)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, m["error"], "不可达")

	// 缺少参数
	w, _ = hPerformJSON(t, r, http.MethodPost, "/config/images-repo-sync/test", `{"username":"a"}`, nil)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// 快照先于 item_started 到达（真实链路常态：irs 任务在订阅 SSE 前已开始）：
// 记录被推进到 syncing 时也要带上服务端记录的开始时间，最终 duration 不应为 0
func TestSyncHandler_ImagesRepoSync_SnapshotFirstSetsStartedAt(t *testing.T) {
	h, db := syncSetup(t)
	acrID := hSeedAcrRegistry(t, db, "127.0.0.1:1", "lpx03", true)
	const sourceRef, targetRef = "docker.1102345.xyz/library/nginx:1.25", "127.0.0.1:1/lpx03/nginx:1.25"
	startedAt := time.Now().Add(-30 * time.Second)

	fake := irsSingleFake(sourceRef, targetRef)
	fake.events = []services.ImagesRepoSyncEvent{
		{Type: services.ImagesRepoSyncEventSnapshot, Snapshot: &services.ImagesRepoSyncTask{
			ID: 42, Status: services.ImagesRepoSyncTaskStatusRunning, Total: 1,
			Items: []services.ImagesRepoSyncTaskItem{{
				ID: 1, SourceRef: sourceRef, TargetRef: targetRef,
				Status: services.ImagesRepoSyncTaskStatusRunning, StartedAt: &startedAt,
			}},
		}},
		{Type: services.ImagesRepoSyncEventItemSuccess, ItemID: 1, TargetRef: targetRef, Time: time.Now()},
		{Type: services.ImagesRepoSyncEventTaskFinished, Time: time.Now(),
			Finished: &services.ImagesRepoSyncFinishedData{Status: services.ImagesRepoSyncTaskStatusSuccess, Succeeded: 1}},
	}
	h.SetImagesRepoSyncClientFactory(func() (services.ImagesRepoSyncClient, services.ImagesRepoSyncConfig, error) {
		return fake, fake.cfg, nil
	})

	taskID := irsSubmit(t, irsRouter(h), fmt.Sprintf(`{"images":["nginx:1.25"],"engine":"images_repo_sync","sync_mode":"flat","acr_registry_id":%d}`, acrID))
	task := irsWaitTerminal(t, db, taskID)
	require.Equal(t, models.TaskStatusCompleted, task.Status)

	var record models.ImageSyncRecord
	require.NoError(t, db.Where("task_id = ?", taskID).First(&record).Error)
	require.Equal(t, models.SyncStatusSuccess, record.SyncStatus)
	require.NotNil(t, record.StartedAt, "快照路径也应回填 started_at")
	assert.WithinDuration(t, startedAt, *record.StartedAt, time.Second)
	assert.GreaterOrEqual(t, record.Duration, int64(25), "duration 应按 started_at 计算")
}

// 架构取值与 images-repo-sync 对齐：新增 amd64arm64（仅 linux/amd64 + linux/arm64）；
// 未指定架构时默认取 amd64arm64；未同步该类型前平台会把它当非法值拒掉
func TestSyncHandler_ImagesRepoSync_ArchAMD64ARM64(t *testing.T) {
	h, db := syncSetup(t)
	acrID := hSeedAcrRegistry(t, db, "127.0.0.1:1", "lpx03", true)
	const sourceRef, targetRef = "docker.1102345.xyz/library/nginx:1.25", "127.0.0.1:1/lpx03/nginx:1.25"
	fake := irsSingleFake(sourceRef, targetRef)
	h.SetImagesRepoSyncClientFactory(func() (services.ImagesRepoSyncClient, services.ImagesRepoSyncConfig, error) {
		return fake, fake.cfg, nil
	})
	r := irsRouter(h)

	t.Run("显式指定 amd64arm64 原样透传给服务端", func(t *testing.T) {
		taskID := irsSubmit(t, r, fmt.Sprintf(`{"images":["nginx:1.25"],"engine":"images_repo_sync","sync_mode":"flat","architecture":"amd64arm64","acr_registry_id":%d}`, acrID))
		task := irsWaitTerminal(t, db, taskID)
		require.Equal(t, models.TaskStatusCompleted, task.Status, task.ErrorMessage)
		assert.Equal(t, models.SyncArchAMD64ARM64, task.Arch)

		fake.mu.Lock()
		reqs := append([]services.ImagesRepoSyncCreateTaskRequest(nil), fake.createReqs...)
		fake.mu.Unlock()
		require.NotEmpty(t, reqs)
		assert.Equal(t, "amd64arm64", reqs[len(reqs)-1].Arch)
	})

	t.Run("批量任务逐条声明 amd64arm64 也可通过校验", func(t *testing.T) {
		body := fmt.Sprintf(`{"images":[{"source_image":"nginx:1.25","architecture":"amd64arm64"},{"source_image":"redis:7","architecture":"amd64arm64"}],"engine":"images_repo_sync","sync_mode":"flat","acr_registry_id":%d}`, acrID)
		w, m := hPerformJSON(t, r, http.MethodPost, "/sync/batch", body, nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		taskID, _ := m["task_id"].(string)
		task := irsWaitTerminal(t, db, taskID)
		assert.Equal(t, "amd64arm64", task.Arch)
	})

	t.Run("系统配置的默认架构可设为 amd64arm64，未指定架构的任务沿用它", func(t *testing.T) {
		// 直接写库模拟「系统配置」页保存了默认架构；引擎读配置构造客户端
		cs := services.NewConfigService(db, h.gitServiceFactory.GetEncryptionService(), hNewLogrus())
		require.NoError(t, cs.SetImagesRepoSyncConfig(services.ImagesRepoSyncConfig{
			BaseURL: "http://irs.test", Username: "u", Password: "p", DefaultArch: models.SyncArchAMD64ARM64,
		}))
		require.Equal(t, models.SyncArchAMD64ARM64, cs.GetImagesRepoSyncConfig().DefaultArch)

		// 未注入 fake 时引擎会按库配置真实发请求，这里改用真实客户端 + httptest 验证透传值
		var gotArch string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/api/auth/login" {
				_, _ = w.Write([]byte(`{"data":{"token":"t"}}`))
				return
			}
			switch req.URL.Path {
			case "/api/registries":
				_, _ = w.Write([]byte(`{"data":[{"id":5,"name":"disp-lpx03","host":"127.0.0.1:1","type":"acr"}]}`))
			case "/api/tasks":
				var body services.ImagesRepoSyncCreateTaskRequest
				_ = json.NewDecoder(req.Body).Decode(&body)
				gotArch = body.Arch
				_, _ = w.Write([]byte(`{"data":{"id":9,"status":"success","total":1,"succeeded":1,"items":[{"id":1,"source_ref":"docker.1102345.xyz/library/nginx:1.25","target_ref":"` + targetRef + `","status":"success"}]}}`))
			case "/api/tasks/9":
				_, _ = w.Write([]byte(`{"data":{"id":9,"status":"success","total":1,"succeeded":1,"items":[{"id":1,"source_ref":"docker.1102345.xyz/library/nginx:1.25","target_ref":"` + targetRef + `","status":"success"}]}}`))
			default:
				http.NotFound(w, req)
			}
		}))
		defer ts.Close()
		require.NoError(t, cs.SetImagesRepoSyncConfig(services.ImagesRepoSyncConfig{
			BaseURL: ts.URL, Username: "u", Password: "p", DefaultArch: models.SyncArchAMD64ARM64,
		}))
		// 恢复为按库配置构造客户端（不再使用注入的 fake）
		h.SetImagesRepoSyncClientFactory(nil)

		taskID := irsSubmit(t, r, fmt.Sprintf(`{"images":["nginx:1.25"],"engine":"images_repo_sync","sync_mode":"flat","acr_registry_id":%d}`, acrID))
		task := irsWaitTerminal(t, db, taskID)
		assert.Equal(t, models.SyncArchAMD64ARM64, task.Arch)
		assert.Equal(t, "amd64arm64", gotArch)
	})
}

func TestModels_IsValidSyncArch(t *testing.T) {
	for _, a := range []string{"", "all", "amd64", "arm64", "amd64arm64"} {
		assert.True(t, models.IsValidSyncArch(a), "arch %q 应合法", a)
	}
	for _, a := range []string{"AMD64", "amd64,arm64", "amd64-arm64", "armv7", "riscv64"} {
		assert.False(t, models.IsValidSyncArch(a), "arch %q 应非法", a)
	}
	assert.Equal(t, 10, len(models.SyncArchAMD64ARM64), "amd64arm64 需 ≤ SyncTask.Arch 列宽 varchar(16)")
}
