// Package services — images_repo_sync.go 实现 images-repo-sync（irs）服务的 HTTP 客户端。
//
// 平台的「接口同步」引擎通过本客户端调用内网部署的 images-repo-sync：
//   - 账号密码换取 JWT（服务端只支持这一种鉴权，token 24 小时有效，401 时自动重登）
//   - 目标仓库登记（创建任务只引用服务端「仓库管理」里已登记的仓库 ID）
//   - 创建/查询同步任务
//   - 订阅任务 SSE 事件流获取逐行日志（服务端不持久化日志，必须在任务运行期间消费）
//
// 协议参考 images-repo-sync 仓库：internal/api/{auth,registry,task}.go、internal/task/manager.go。
package services

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ImagesRepoSyncClient images-repo-sync 服务客户端接口
type ImagesRepoSyncClient interface {
	// TestConnection 健康检查并登录，用于「系统配置 → 测试连接」
	TestConnection(ctx context.Context) error
	// EnsureRegistry 确保目标仓库已在服务端登记（按 host 匹配，不存在则创建），返回仓库 ID
	EnsureRegistry(ctx context.Context, in ImagesRepoSyncRegistryInput) (uint, error)
	// CreateTask 创建同步任务，返回含明细（items）的任务视图
	CreateTask(ctx context.Context, req ImagesRepoSyncCreateTaskRequest) (*ImagesRepoSyncTask, error)
	// GetTask 查询任务详情（含明细）
	GetTask(ctx context.Context, taskID uint) (*ImagesRepoSyncTask, error)
	// StreamTask 订阅任务事件流并逐条回调；回调返回 false 时主动断开。
	// 流正常结束（服务端关闭）时返回 nil，由调用方根据是否收到 task_finished 判断任务是否结束
	StreamTask(ctx context.Context, taskID uint, fn func(ImagesRepoSyncEvent) bool) error
}

// ImagesRepoSyncAPIError 服务端返回的非 2xx 响应
type ImagesRepoSyncAPIError struct {
	Status  int
	Message string
}

func (e *ImagesRepoSyncAPIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("images-repo-sync 返回 HTTP %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("images-repo-sync 返回 HTTP %d", e.Status)
}

// IsNotFound 任务/资源在服务端不存在（404）
func (e *ImagesRepoSyncAPIError) IsNotFound() bool { return e.Status == http.StatusNotFound }

// ImagesRepoSyncNotFoundErr 服务端返回 404 时 IsNotFound 为 true
func IsImagesRepoSyncNotFound(err error) bool {
	var apiErr *ImagesRepoSyncAPIError
	return errors.As(err, &apiErr) && apiErr.IsNotFound()
}

// images-repo-sync 任务/明细状态取值（与服务端 model.go 保持一致）
const (
	ImagesRepoSyncTaskStatusPending  = "pending"
	ImagesRepoSyncTaskStatusRunning  = "running"
	ImagesRepoSyncTaskStatusSuccess  = "success"
	ImagesRepoSyncTaskStatusFailed   = "failed"
	ImagesRepoSyncTaskStatusCanceled = "canceled"

	ImagesRepoSyncItemStatusSkipped = "skipped"
)

// IsImagesRepoSyncTerminalStatus 判断任务是否已到达终态
func IsImagesRepoSyncTerminalStatus(status string) bool {
	switch status {
	case ImagesRepoSyncTaskStatusSuccess, ImagesRepoSyncTaskStatusFailed, ImagesRepoSyncTaskStatusCanceled:
		return true
	}
	return false
}

// images-repo-sync SSE 事件类型
const (
	ImagesRepoSyncEventSnapshot     = "snapshot"      // 连接后首帧，data 为完整任务视图（含明细）
	ImagesRepoSyncEventTaskStarted  = "task_started"  // 任务开始
	ImagesRepoSyncEventItemStarted  = "item_started"  // 某条明细开始同步
	ImagesRepoSyncEventItemProgress = "item_progress" // 日志行（message 为 skopeo 输出的一行）
	ImagesRepoSyncEventItemSuccess  = "item_success"  // 明细成功，data.digest
	ImagesRepoSyncEventItemFailed   = "item_failed"   // 明细失败或跳过，message 为原因
	ImagesRepoSyncEventTaskFinished = "task_finished" // 任务结束
	ImagesRepoSyncEventLog          = "log"           // 任务级日志行
)

// ImagesRepoSyncRegistryInput 登记目标仓库所需的信息
type ImagesRepoSyncRegistryInput struct {
	Name     string // 服务端仓库列表中的名称（平台内唯一）
	Host     string // 仓库地址
	Type     string // acr / swr / harbor / generic
	Username string
	Password string
}

// ImagesRepoSyncRegistry 服务端已登记的仓库
type ImagesRepoSyncRegistry struct {
	ID             uint   `json:"id"`
	Name           string `json:"name"`
	Host           string `json:"host"`
	Type           string `json:"type"`
	Username       string `json:"username"`
	HasPassword    bool   `json:"has_password"`
	Insecure       bool   `json:"insecure"`
	DefaultProject string `json:"default_project"`
	InSourceGroup  bool   `json:"in_source_group"`
}

// ImagesRepoSyncCreateTaskRequest POST /api/tasks 请求体
type ImagesRepoSyncCreateTaskRequest struct {
	TargetRegistryIDs []uint   `json:"target_registry_ids"`
	Mode              string   `json:"mode"`
	TargetProject     string   `json:"target_project"`
	Arch              string   `json:"arch"`
	Refs              []string `json:"refs"`
}

// ImagesRepoSyncTaskItem 任务明细（一条源镜像 × 一个目标仓库）
type ImagesRepoSyncTaskItem struct {
	ID         uint       `json:"id"`
	SourceRef  string     `json:"source_ref"`
	TargetRef  string     `json:"target_ref"`
	Status     string     `json:"status"`
	Error      string     `json:"error"`
	Digest     string     `json:"digest"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

// ImagesRepoSyncTask 任务视图
type ImagesRepoSyncTask struct {
	ID            uint                     `json:"id"`
	Status        string                   `json:"status"`
	Error         string                   `json:"error"`
	Mode          string                   `json:"mode"`
	TargetProject string                   `json:"target_project"`
	Arch          string                   `json:"arch"`
	Total         int                      `json:"total"`
	Succeeded     int                      `json:"succeeded"`
	Failed        int                      `json:"failed"`
	Skipped       int                      `json:"skipped"`
	RetryCount    int                      `json:"retry_count"`
	Items         []ImagesRepoSyncTaskItem `json:"items"`
}

// IsTerminal 任务是否已结束
func (t *ImagesRepoSyncTask) IsTerminal() bool {
	return IsImagesRepoSyncTerminalStatus(t.Status)
}

// ImagesRepoSyncFinishedData task_finished 事件的 data 载荷
type ImagesRepoSyncFinishedData struct {
	Status    string `json:"status"`
	Succeeded int    `json:"succeeded"`
	Failed    int    `json:"failed"`
	Skipped   int    `json:"skipped"`
}

// ImagesRepoSyncItemResultData item_success 事件的 data 载荷
type ImagesRepoSyncItemResultData struct {
	Digest string `json:"digest"`
}

// ImagesRepoSyncEvent SSE 事件（已解析 data 载荷）
type ImagesRepoSyncEvent struct {
	Type      string          `json:"type"`
	TaskID    uint            `json:"task_id"`
	ItemID    uint            `json:"item_id"`
	SourceRef string          `json:"source_ref"`
	TargetRef string          `json:"target_ref"`
	Message   string          `json:"message"`
	Data      json.RawMessage `json:"data"`
	Time      time.Time       `json:"time"`

	// Snapshot 仅 snapshot 事件有值：连接时刻的任务完整视图
	Snapshot *ImagesRepoSyncTask `json:"-"`
	// Finished 仅 task_finished 事件有值
	Finished *ImagesRepoSyncFinishedData `json:"-"`
	// Digest 仅 item_success 事件有值
	Digest string `json:"-"`
}

// imagesRepoSyncClient ImagesRepoSyncClient 的 net/http 实现
type imagesRepoSyncClient struct {
	cfg      ImagesRepoSyncConfig
	http     *http.Client // 普通 JSON 请求，带超时
	streamIO *http.Client // SSE 长连接，不设整体超时，生命周期由 ctx 控制

	mu    sync.Mutex
	token string
}

// NewImagesRepoSyncClient 根据连接配置创建客户端
func NewImagesRepoSyncClient(cfg ImagesRepoSyncConfig) ImagesRepoSyncClient {
	return &imagesRepoSyncClient{
		cfg:      cfg,
		http:     &http.Client{Timeout: 30 * time.Second},
		streamIO: &http.Client{},
	}
}

// NormalizeImagesRepoSyncURL 规范化服务地址：补 http:// 前缀、去尾斜杠
func NormalizeImagesRepoSyncURL(baseURL string) string {
	s := strings.TrimSpace(baseURL)
	if s != "" && !strings.Contains(s, "://") {
		s = "http://" + s
	}
	return strings.TrimRight(s, "/")
}

// NormalizeRegistryHost 规范化仓库地址用于比较：剥掉 https:// 与首尾斜杠（http:// 保留，表示明文仓库）
func NormalizeRegistryHost(host string) string {
	host = strings.TrimSpace(host)
	host = strings.TrimPrefix(host, "https://")
	host = strings.Trim(host, "/")
	return strings.ToLower(host)
}

func (c *imagesRepoSyncClient) baseURL() string {
	return NormalizeImagesRepoSyncURL(c.cfg.BaseURL)
}

// TestConnection 健康检查（公开接口）后尝试登录
func (c *imagesRepoSyncClient) TestConnection(ctx context.Context) error {
	if c.cfg.BaseURL == "" {
		return fmt.Errorf("未配置接口同步服务地址")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL()+"/api/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("接口同步服务不可达: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("接口同步服务健康检查失败: HTTP %d", resp.StatusCode)
	}
	return c.login(ctx)
}

// login 用账号密码换取 token 并缓存
func (c *imagesRepoSyncClient) login(ctx context.Context) error {
	if c.cfg.Username == "" || c.cfg.Password == "" {
		return fmt.Errorf("未配置接口同步服务的账号或密码")
	}
	payload, _ := json.Marshal(map[string]any{
		"username":    c.cfg.Username,
		"password":    c.cfg.Password,
		"remember_me": false,
	})
	// doJSONOnce 已解开 {data} 信封，这里直接按 data 载荷解析
	var out struct {
		Token string `json:"token"`
	}
	if err := c.doJSONOnce(ctx, http.MethodPost, "/api/auth/login", payload, &out); err != nil {
		return err
	}
	if out.Token == "" {
		return fmt.Errorf("接口同步服务登录响应异常，未取到 token")
	}

	c.mu.Lock()
	c.token = out.Token
	c.mu.Unlock()
	return nil
}

// EnsureRegistry 按 host 查找已登记的仓库，不存在则创建
func (c *imagesRepoSyncClient) EnsureRegistry(ctx context.Context, in ImagesRepoSyncRegistryInput) (uint, error) {
	var registries []ImagesRepoSyncRegistry
	if err := c.doJSON(ctx, http.MethodGet, "/api/registries", nil, &registries); err != nil {
		return 0, err
	}

	want := NormalizeRegistryHost(in.Host)
	for _, reg := range registries {
		if NormalizeRegistryHost(reg.Host) == want {
			return reg.ID, nil
		}
	}

	regType := strings.TrimSpace(in.Type)
	if regType == "" {
		regType = "generic"
	}
	payload, _ := json.Marshal(map[string]any{
		"name":     in.Name,
		"host":     strings.TrimSpace(in.Host),
		"type":     regType,
		"username": in.Username,
		"password": in.Password,
	})
	var created ImagesRepoSyncRegistry
	if err := c.doJSON(ctx, http.MethodPost, "/api/registries", payload, &created); err != nil {
		return 0, err
	}
	if created.ID == 0 {
		return 0, fmt.Errorf("登记目标仓库失败：服务端未返回仓库 ID")
	}
	return created.ID, nil
}

// CreateTask POST /api/tasks
func (c *imagesRepoSyncClient) CreateTask(ctx context.Context, req ImagesRepoSyncCreateTaskRequest) (*ImagesRepoSyncTask, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	var task ImagesRepoSyncTask
	if err := c.doJSON(ctx, http.MethodPost, "/api/tasks", payload, &task); err != nil {
		return nil, err
	}
	return &task, nil
}

// GetTask GET /api/tasks/:id
func (c *imagesRepoSyncClient) GetTask(ctx context.Context, taskID uint) (*ImagesRepoSyncTask, error) {
	var task ImagesRepoSyncTask
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/api/tasks/%d", taskID), nil, &task); err != nil {
		return nil, err
	}
	return &task, nil
}

// doJSON 执行请求；401 时重登一次后重试
func (c *imagesRepoSyncClient) doJSON(ctx context.Context, method, path string, body []byte, out any) error {
	err := c.doJSONOnce(ctx, method, path, body, out)
	var apiErr *ImagesRepoSyncAPIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized {
		if loginErr := c.login(ctx); loginErr != nil {
			return loginErr
		}
		return c.doJSONOnce(ctx, method, path, body, out)
	}
	return err
}

// doJSONOnce 发送单次 JSON 请求，解包 {data}/{error} 信封到 out
func (c *imagesRepoSyncClient) doJSONOnce(ctx context.Context, method, path string, body []byte, out any) error {
	if c.cfg.BaseURL == "" {
		return fmt.Errorf("未配置接口同步服务地址")
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL()+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c.setAuth(req)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "docker-image-sync-platform")

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("请求接口同步服务失败: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("读取接口同步服务响应失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := ""
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			msg = e.Error
		} else if len(raw) > 0 {
			msg = strings.TrimSpace(string(raw))
			if len(msg) > 300 {
				msg = msg[:300] + "..."
			}
		}
		return &ImagesRepoSyncAPIError{Status: resp.StatusCode, Message: msg}
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("接口同步服务响应不是合法 JSON: %w", err)
	}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		return nil
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("解析接口同步服务响应失败: %w", err)
	}
	return nil
}

func (c *imagesRepoSyncClient) setAuth(req *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
}

// StreamTask GET /api/tasks/:id/stream，按 SSE 帧逐条回调
func (c *imagesRepoSyncClient) StreamTask(ctx context.Context, taskID uint, fn func(ImagesRepoSyncEvent) bool) error {
	err := c.streamOnce(ctx, taskID, fn)
	var apiErr *ImagesRepoSyncAPIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized {
		if loginErr := c.login(ctx); loginErr != nil {
			return loginErr
		}
		return c.streamOnce(ctx, taskID, fn)
	}
	return err
}

func (c *imagesRepoSyncClient) streamOnce(ctx context.Context, taskID uint, fn func(ImagesRepoSyncEvent) bool) error {
	if c.cfg.BaseURL == "" {
		return fmt.Errorf("未配置接口同步服务地址")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/tasks/%d/stream", c.baseURL(), taskID), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	c.setAuth(req)
	req.Header.Set("User-Agent", "docker-image-sync-platform")
	req.Header.Set("Cache-Control", "no-cache")

	resp, err := c.streamIO.Do(req)
	if err != nil {
		return fmt.Errorf("连接接口同步事件流失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := strings.TrimSpace(string(raw))
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			msg = e.Error
		}
		return &ImagesRepoSyncAPIError{Status: resp.StatusCode, Message: msg}
	}

	// 按 SSE 帧解析：event:/data: 成对出现，空行表示一条事件结束；注释行（: ping 心跳）跳过。
	var event string
	var data bytes.Buffer
	dispatch := func() bool {
		if event == "" && data.Len() == 0 {
			return true
		}
		ev := ImagesRepoSyncEvent{Type: strings.TrimSpace(event)}
		if data.Len() > 0 {
			_ = json.Unmarshal(data.Bytes(), &ev) // 解析失败的事件仍向上传递（含原始 Message/Time 零值）
			if len(ev.Data) > 0 {
				switch ev.Type {
				case ImagesRepoSyncEventSnapshot:
					var snap ImagesRepoSyncTask
					if json.Unmarshal(ev.Data, &snap) == nil {
						ev.Snapshot = &snap
					}
				case ImagesRepoSyncEventTaskFinished:
					var fin ImagesRepoSyncFinishedData
					if json.Unmarshal(ev.Data, &fin) == nil {
						ev.Finished = &fin
					}
				case ImagesRepoSyncEventItemSuccess:
					var res ImagesRepoSyncItemResultData
					if json.Unmarshal(ev.Data, &res) == nil {
						ev.Digest = res.Digest
					}
				}
			}
		}
		event = ""
		data.Reset()
		return fn(ev)
	}

	br := bufio.NewReaderSize(resp.Body, 64<<10)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		line, readErr := br.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			if (event != "" || data.Len() > 0) && !dispatch() {
				return nil
			}
		case strings.HasPrefix(line, ":"):
			// 心跳注释，忽略
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimPrefix(line, "event:")
			event = strings.TrimPrefix(event, " ")
		case strings.HasPrefix(line, "data:"):
			chunk := strings.TrimPrefix(line, "data:")
			chunk = strings.TrimPrefix(chunk, " ")
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(chunk)
		}
		if readErr != nil {
			if readErr == io.EOF {
				if event != "" || data.Len() > 0 {
					_ = dispatch()
				}
				return nil
			}
			return readErr
		}
	}
}

// ---------------------------------------------------------------------------
// 源镜像地址解析与目标地址拼接（规则与 images-repo-sync internal/skopeo/ref.go 一致）
// ---------------------------------------------------------------------------

// dockerHubHosts 视为 Docker Hub 的主机名写法
var dockerHubHosts = map[string]bool{
	"docker.io":            true,
	"index.docker.io":      true,
	"registry-1.docker.io": true,
}

// ImagesRepoSyncRef 解析后的镜像引用
type ImagesRepoSyncRef struct {
	Host   string // 主机名（Docker Hub 统一归一为 docker.io）
	Path   string // 不含主机名的完整路径（Docker Hub 官方镜像补 library/）
	Digest string // 形如 @sha256:...，为空表示按 tag 引用
	Tag    string // 为空且 Digest 为空时默认 latest
}

// Reference 返回不含主机名的「路径:tag」或「路径@digest」
func (r ImagesRepoSyncRef) Reference() string {
	if r.Digest != "" {
		return r.Path + r.Digest
	}
	tag := r.Tag
	if tag == "" {
		tag = "latest"
	}
	return r.Path + ":" + tag
}

// ParseImagesRepoSyncRef 解析镜像引用（支持 docker:// 前缀、无主机名的 Docker Hub 简写、digest 引用）
func ParseImagesRepoSyncRef(ref string) ImagesRepoSyncRef {
	ref = strings.TrimSpace(ref)
	ref = strings.TrimPrefix(ref, "docker://")
	ref = strings.TrimPrefix(ref, "https://")
	ref = strings.TrimPrefix(ref, "http://")
	ref = strings.Trim(ref, "/")

	host := "docker.io"
	path := ref
	if idx := strings.Index(ref, "/"); idx > 0 {
		first := ref[:idx]
		if strings.Contains(first, ".") || strings.Contains(first, ":") || first == "localhost" {
			host = first
			path = ref[idx+1:]
		}
	}
	if dockerHubHosts[strings.ToLower(host)] {
		host = "docker.io"
		if !strings.Contains(path, "/") {
			path = "library/" + path
		}
	}

	parsed := ImagesRepoSyncRef{Host: strings.ToLower(host), Path: path}
	// digest 引用：路径中含 @，不补默认 tag
	if at := strings.LastIndex(path, "@"); at > 0 && !strings.Contains(path[at:], "/") {
		parsed.Path = path[:at]
		parsed.Digest = path[at:]
		return parsed
	}
	// tag：仅当最后一个 '/' 之后含 ':' 时才算 tag（兼容带端口的主机名）
	if slash := strings.LastIndex(path, "/"); slash >= 0 {
		seg := path[slash+1:]
		if colon := strings.LastIndex(seg, ":"); colon > 0 {
			parsed.Path = path[:slash+1+len(seg[:colon])]
			parsed.Tag = seg[colon+1:]
		}
	} else if colon := strings.LastIndex(path, ":"); colon > 0 {
		parsed.Path = path[:colon]
		parsed.Tag = path[colon+1:]
	}
	return parsed
}

// RewriteSourceForImagesRepoSync 把 Docker Hub 源镜像改写为经代理域名拉取的地址。
//
// images-repo-sync 没有「镜像加速地址」配置，拉取哪个主机完全由源地址决定；要让任务经
// Cloudflare Worker 代理（如 docker.1102345.xyz）拉取 Docker Hub 镜像，调用方必须直接把
// 代理域名写进源地址。非 Docker Hub 源原样返回（保持调用方给的原始写法）。
func RewriteSourceForImagesRepoSync(ref, proxyHost string) string {
	proxyHost = strings.TrimSpace(proxyHost)
	proxyHost = strings.TrimPrefix(proxyHost, "https://")
	proxyHost = strings.Trim(proxyHost, "/")
	if proxyHost == "" {
		return strings.TrimSpace(ref)
	}

	parsed := ParseImagesRepoSyncRef(ref)
	if parsed.Host != "docker.io" {
		return strings.TrimSpace(ref)
	}
	return proxyHost + "/" + parsed.Reference()
}

// BuildImagesRepoSyncTarget 按同步模式预览目标镜像地址（规则同 images-repo-sync，不含凭证）。
// 仓库地址中的 http(s):// 前缀会被剥掉——拉取地址从不带协议。
func BuildImagesRepoSyncTarget(sourceRef, mode, registryURL, namespace string) string {
	parsed := ParseImagesRepoSyncRef(sourceRef)
	registryURL = strings.TrimSpace(registryURL)
	registryURL = strings.TrimPrefix(registryURL, "https://")
	registryURL = strings.TrimPrefix(registryURL, "http://")
	registryURL = strings.TrimRight(registryURL, "/")
	namespace = strings.Trim(strings.TrimSpace(namespace), "/")

	var path string
	switch mode {
	case "flat":
		name := parsed.Path
		if slash := strings.LastIndex(name, "/"); slash >= 0 {
			name = name[slash+1:]
		}
		path = namespace + "/" + name
	case "preserve_path":
		path = namespace + "/" + parsed.Path
	case "replace_host":
		path = parsed.Path
	default:
		return ""
	}
	if namespace == "" && mode != "replace_host" {
		// 没有默认项目时退化为仅替换仓库地址，避免拼出 "reg//name"
		path = strings.TrimPrefix(path, "/")
	}

	// digest 引用保留 @sha256:...，否则补 tag（缺省 latest）
	suffix := ":" + parsed.Tag
	if parsed.Digest != "" {
		suffix = parsed.Digest
	} else if parsed.Tag == "" {
		suffix = ":latest"
	}
	return registryURL + "/" + path + suffix
}
