package services

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"docker-image-sync-platform/internal/models"
)

// fakeIRSServer 用 httptest 模拟 images-repo-sync 服务端：JWT 鉴权、登录、仓库登记、
// 任务创建/查询与 SSE 事件流。state.errOnceFirst401 让首个鉴权请求返回 401 以验证自动重登。
type fakeIRSState struct {
	mu            sync.Mutex
	loginCalls    int
	createdRegs   []map[string]any
	createTaskReq ImagesRepoSyncCreateTaskRequest
	task          ImagesRepoSyncTask
	rejectCreate  bool
	streamFrames  string
	closeStream   bool // 发完帧后主动断开（模拟事件流中断）
}

func (s *fakeIRSState) writeSSE(w http.ResponseWriter, frames string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	for _, frame := range strings.Split(strings.TrimSpace(frames), "\n\n") {
		if frame == "" {
			continue
		}
		fmt.Fprintf(w, "%s\n\n", frame)
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func newFakeIRSServer(t *testing.T) (*httptest.Server, *fakeIRSState) {
	t.Helper()
	st := &fakeIRSState{}
	mux := http.NewServeMux()

	mux.HandleFunc("/api/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	mux.HandleFunc("/api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		st.loginCalls++
		st.mu.Unlock()
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Username != "admin" || req.Password != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"用户名或密码错误"}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"token":"t-ok","expires_at":"2026-12-26T00:00:00Z","user":{"username":"admin"}}}`))
	})

	auth := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "Bearer t-ok" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"未登录"}`))
			return false
		}
		return true
	}

	mux.HandleFunc("/api/registries", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		if r.Method == http.MethodPost {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			body["id"] = float64(100 + len(st.createdRegs))
			st.createdRegs = append(st.createdRegs, body)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": body})
			return
		}
		regs := []map[string]any{
			{"id": 1, "name": "existing", "host": "registry.cn-hangzhou.aliyuncs.com", "type": "acr", "username": "u", "has_password": true},
		}
		for _, reg := range st.createdRegs {
			regs = append(regs, reg)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": regs})
	})

	mux.HandleFunc("/api/tasks", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.rejectCreate {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"解析镜像失败"}`))
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&st.createTaskReq)
		st.task = ImagesRepoSyncTask{
			ID: 7, Status: ImagesRepoSyncTaskStatusPending, Mode: st.createTaskReq.Mode,
			TargetProject: st.createTaskReq.TargetProject, Arch: st.createTaskReq.Arch, Total: len(st.createTaskReq.Refs),
		}
		for i, ref := range st.createTaskReq.Refs {
			st.task.Items = append(st.task.Items, ImagesRepoSyncTaskItem{
				ID: uint(i + 1), SourceRef: ref, TargetRef: fmt.Sprintf("reg.example.com/mirror/img%d:latest", i+1),
				Status: ImagesRepoSyncTaskStatusPending,
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": st.task})
	})

	mux.HandleFunc("/api/tasks/7", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		task := st.task
		task.Status = ImagesRepoSyncTaskStatusSuccess
		for i := range task.Items {
			task.Items[i].Status = ImagesRepoSyncTaskStatusSuccess
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": task})
	})

	mux.HandleFunc("/api/tasks/7/stream", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		st.mu.Lock()
		frames := st.streamFrames
		closeStream := st.closeStream
		st.mu.Unlock()
		st.writeSSE(w, frames)
		if closeStream {
			// 模拟服务端异常断开：使用 Hijack 直接关闭连接而不发 EOF 帧
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
					return
				}
			}
		}
	})

	mux.HandleFunc("/api/tasks/999", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"任务不存在"}`))
	})

	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts, st
}

func irsTestConfig(url string) ImagesRepoSyncConfig {
	return ImagesRepoSyncConfig{BaseURL: url, Username: "admin", Password: "secret"}
}

// sseEvent 构造一帧服务端事件
func sseEvent(event string, payload map[string]any) string {
	payload["type"] = event
	if _, ok := payload["time"]; !ok {
		payload["time"] = "2026-12-25T12:00:00Z"
	}
	data, _ := json.Marshal(payload)
	return fmt.Sprintf("event: %s\ndata: %s", event, data)
}

func TestImagesRepoSyncClient_TestConnection(t *testing.T) {
	ts, st := newFakeIRSServer(t)

	err := NewImagesRepoSyncClient(irsTestConfig(ts.URL)).TestConnection(context.Background())
	require.NoError(t, err)
	st.mu.Lock()
	assert.Equal(t, 1, st.loginCalls)
	st.mu.Unlock()

	// 密码错误 → 登录失败
	bad := irsTestConfig(ts.URL)
	bad.Password = "wrong"
	err = NewImagesRepoSyncClient(bad).TestConnection(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "用户名或密码错误")
}

func TestImagesRepoSyncClient_TestConnection_Unreachable(t *testing.T) {
	err := NewImagesRepoSyncClient(irsTestConfig("http://127.0.0.1:1")).TestConnection(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "不可达")
}

func TestImagesRepoSyncClient_EnsureRegistry(t *testing.T) {
	ts, st := newFakeIRSServer(t)
	ctx := context.Background()

	in := ImagesRepoSyncRegistryInput{
		Name:     "disp-lpx03",
		Host:     "https://registry.cn-hangzhou.aliyuncs.com/",
		Type:     "acr",
		Username: "u",
		Password: "p",
	}
	id, err := NewImagesRepoSyncClient(irsTestConfig(ts.URL)).EnsureRegistry(ctx, in)
	require.NoError(t, err)
	// 已存在同地址仓库：直接复用其 ID，不新建
	assert.Equal(t, uint(1), id)
	st.mu.Lock()
	assert.Empty(t, st.createdRegs)
	st.mu.Unlock()

	in.Host = "swr.cn-north-4.myhuaweicloud.com"
	in.Type = ""
	id, err = NewImagesRepoSyncClient(irsTestConfig(ts.URL)).EnsureRegistry(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, uint(100), id)
	st.mu.Lock()
	require.Len(t, st.createdRegs, 1)
	assert.Equal(t, "generic", st.createdRegs[0]["type"]) // 未指定类型时默认 generic
	assert.Equal(t, "p", st.createdRegs[0]["password"])
	st.mu.Unlock()
}

func TestImagesRepoSyncClient_CreateAndGetTask(t *testing.T) {
	ts, st := newFakeIRSServer(t)
	ctx := context.Background()
	client := NewImagesRepoSyncClient(irsTestConfig(ts.URL))

	task, err := client.CreateTask(ctx, ImagesRepoSyncCreateTaskRequest{
		TargetRegistryIDs: []uint{1},
		Mode:              "preserve_path",
		TargetProject:     "mirror",
		Arch:              "all",
		Refs:              []string{"nginx:1.25", "bitnami/redis:7.0"},
	})
	require.NoError(t, err)
	assert.Equal(t, uint(7), task.ID)
	assert.Equal(t, ImagesRepoSyncTaskStatusPending, task.Status)
	require.Len(t, task.Items, 2)
	assert.Equal(t, "reg.example.com/mirror/img1:latest", task.Items[0].TargetRef)
	assert.False(t, task.IsTerminal())

	st.mu.Lock()
	assert.Equal(t, "preserve_path", st.createTaskReq.Mode)
	assert.Equal(t, []uint{1}, st.createTaskReq.TargetRegistryIDs)
	st.mu.Unlock()

	got, err := client.GetTask(ctx, 7)
	require.NoError(t, err)
	assert.Equal(t, ImagesRepoSyncTaskStatusSuccess, got.Status)
	assert.True(t, got.IsTerminal())
}

func TestImagesRepoSyncClient_CreateTask_ServerError(t *testing.T) {
	ts, st := newFakeIRSServer(t)
	st.mu.Lock()
	st.rejectCreate = true
	st.mu.Unlock()

	_, err := NewImagesRepoSyncClient(irsTestConfig(ts.URL)).CreateTask(context.Background(), ImagesRepoSyncCreateTaskRequest{
		TargetRegistryIDs: []uint{1}, Mode: "flat", Refs: []string{"nginx"},
	})
	require.Error(t, err)
	apiErr, ok := err.(*ImagesRepoSyncAPIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, apiErr.Status)
	assert.Equal(t, "解析镜像失败", apiErr.Message)
}

func TestImagesRepoSyncClient_GetTask_NotFound(t *testing.T) {
	ts, _ := newFakeIRSServer(t)
	_, err := NewImagesRepoSyncClient(irsTestConfig(ts.URL)).GetTask(context.Background(), 999)
	require.Error(t, err)
	assert.True(t, IsImagesRepoSyncNotFound(err))
}

func TestImagesRepoSyncClient_ReLoginOn401(t *testing.T) {
	ts, st := newFakeIRSServer(t)
	client := NewImagesRepoSyncClient(irsTestConfig(ts.URL))
	impl := client.(*imagesRepoSyncClient)
	// 模拟 token 过期：先塞一个无效 token，首个请求应收到 401 并自动重登后重试成功
	impl.token = "expired"
	st.mu.Lock()
	st.streamFrames = sseEvent(ImagesRepoSyncEventTaskFinished, map[string]any{
		"task_id": 7, "data": map[string]any{"status": "success", "succeeded": 1},
	})
	st.mu.Unlock()

	var got []ImagesRepoSyncEvent
	err := client.StreamTask(context.Background(), 7, func(ev ImagesRepoSyncEvent) bool {
		got = append(got, ev)
		return true
	})
	require.NoError(t, err)
	require.Len(t, got, 1)
	st.mu.Lock()
	assert.Equal(t, 1, st.loginCalls)
	st.mu.Unlock()
}

func TestImagesRepoSyncClient_StreamTask_ParsesFrames(t *testing.T) {
	ts, st := newFakeIRSServer(t)
	snapshot := ImagesRepoSyncTask{ID: 7, Status: ImagesRepoSyncTaskStatusRunning, Total: 2, Items: []ImagesRepoSyncTaskItem{
		{ID: 1, SourceRef: "docker.1102345.xyz/library/nginx:1.25", TargetRef: "reg/mirror/nginx:1.25", Status: "running"},
	}}
	// 服务端的 snapshot 帧是事件信封：任务视图放在 data 字段里
	snapJSON, _ := json.Marshal(map[string]any{"type": "snapshot", "task_id": 7, "data": snapshot, "time": "2026-12-25T12:00:00Z"})
	// 包含心跳注释行与被拆成两行的 data（按 SSE 规范以 \n 连接）
	st.mu.Lock()
	st.streamFrames = strings.Join([]string{
		"event: snapshot\ndata: " + string(snapJSON),
		": ping",
		"event: item_progress\n" + `data: {"type":"item_progress","item_id":1,` + "\n" + `data: "message":"Copying blob sha256:abc"}`,
		"event: item_success\ndata: " + `{"type":"item_success","item_id":1,"source_ref":"docker.1102345.xyz/library/nginx:1.25","target_ref":"reg/mirror/nginx:1.25","data":{"digest":"sha256:deadbeef"},"time":"2026-12-25T12:00:05Z"}`,
		sseEvent(ImagesRepoSyncEventTaskFinished, map[string]any{"task_id": 7, "data": map[string]any{"status": "success", "succeeded": 1, "failed": 0}}),
	}, "\n\n")
	st.mu.Unlock()

	var got []ImagesRepoSyncEvent
	err := NewImagesRepoSyncClient(irsTestConfig(ts.URL)).StreamTask(context.Background(), 7, func(ev ImagesRepoSyncEvent) bool {
		got = append(got, ev)
		// 收到结束事件后主动停止接收
		return ev.Type != ImagesRepoSyncEventTaskFinished
	})
	require.NoError(t, err)
	require.Len(t, got, 4)

	assert.Equal(t, ImagesRepoSyncEventSnapshot, got[0].Type)
	require.NotNil(t, got[0].Snapshot)
	assert.Equal(t, ImagesRepoSyncTaskStatusRunning, got[0].Snapshot.Status)
	require.Len(t, got[0].Snapshot.Items, 1)
	assert.Equal(t, "reg/mirror/nginx:1.25", got[0].Snapshot.Items[0].TargetRef)

	assert.Equal(t, ImagesRepoSyncEventItemProgress, got[1].Type)
	assert.Equal(t, uint(1), got[1].ItemID)
	assert.Equal(t, "Copying blob sha256:abc", got[1].Message) // 多行 data 已正确拼接

	assert.Equal(t, ImagesRepoSyncEventItemSuccess, got[2].Type)
	assert.Equal(t, "sha256:deadbeef", got[2].Digest)
	assert.Equal(t, "reg/mirror/nginx:1.25", got[2].TargetRef)
	assert.Equal(t, 2026, got[2].Time.Year())

	assert.Equal(t, ImagesRepoSyncEventTaskFinished, got[3].Type)
	require.NotNil(t, got[3].Finished)
	assert.Equal(t, "success", got[3].Finished.Status)
	assert.Equal(t, 1, got[3].Finished.Succeeded)
}

func TestImagesRepoSyncClient_StreamTask_ServerClosesConnection(t *testing.T) {
	ts, st := newFakeIRSServer(t)
	st.mu.Lock()
	st.streamFrames = sseEvent(ImagesRepoSyncEventItemProgress, map[string]any{"item_id": 1, "message": "Copying blob"})
	st.closeStream = true
	st.mu.Unlock()

	count := 0
	err := NewImagesRepoSyncClient(irsTestConfig(ts.URL)).StreamTask(context.Background(), 7, func(ev ImagesRepoSyncEvent) bool {
		count++
		return true
	})
	// 连接被服务端中断：返回错误，由调用方决定重连
	require.Error(t, err)
}

func TestImagesRepoSyncClient_StreamTask_NotFound(t *testing.T) {
	ts, _ := newFakeIRSServer(t)
	err := NewImagesRepoSyncClient(irsTestConfig(ts.URL)).StreamTask(context.Background(), 999, func(ImagesRepoSyncEvent) bool { return true })
	require.Error(t, err)
	assert.True(t, IsImagesRepoSyncNotFound(err))
}

func TestImagesRepoSyncClient_NotConfigured(t *testing.T) {
	client := NewImagesRepoSyncClient(ImagesRepoSyncConfig{})
	_, err := client.CreateTask(context.Background(), ImagesRepoSyncCreateTaskRequest{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "未配置接口同步服务地址")
}

func TestImagesRepoSyncClient_StreamTask_ContextCancelled(t *testing.T) {
	ts, st := newFakeIRSServer(t)
	st.mu.Lock()
	st.streamFrames = sseEvent(ImagesRepoSyncEventItemProgress, map[string]any{"message": "x"})
	st.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := NewImagesRepoSyncClient(irsTestConfig(ts.URL)).StreamTask(ctx, 7, func(ImagesRepoSyncEvent) bool { return true })
	require.ErrorIs(t, err, context.Canceled)
}

func TestNormalizeHelpers(t *testing.T) {
	assert.Equal(t, "http://192.168.0.15:8081", NormalizeImagesRepoSyncURL(" 192.168.0.15:8081/ "))
	assert.Equal(t, "https://irs.example.com", NormalizeImagesRepoSyncURL("https://irs.example.com/"))
	assert.Equal(t, "", NormalizeImagesRepoSyncURL(""))

	assert.Equal(t, "registry.cn-hangzhou.aliyuncs.com", NormalizeRegistryHost("https://Registry.cn-hangzhou.aliyuncs.com/"))
	assert.Equal(t, "http://harbor.local", NormalizeRegistryHost("http://Harbor.local/"))
}

func TestParseImagesRepoSyncRef(t *testing.T) {
	cases := []struct {
		ref    string
		host   string
		path   string
		tag    string
		digest string
	}{
		{"nginx:1.25", "docker.io", "library/nginx", "1.25", ""},
		{"nginx", "docker.io", "library/nginx", "", ""},
		{" nginx:1.25 ", "docker.io", "library/nginx", "1.25", ""},
		{"bitnami/redis:7.0", "docker.io", "bitnami/redis", "7.0", ""},
		{"docker.io/library/nginx:1.25", "docker.io", "library/nginx", "1.25", ""},
		{"index.docker.io/nginx:latest", "docker.io", "library/nginx", "latest", ""},
		{"docker://quay.io/jetstack/cert-manager-controller:v1.0", "quay.io", "jetstack/cert-manager-controller", "v1.0", ""},
		{"registry:5000/x/y:tag", "registry:5000", "x/y", "tag", ""},
		{"localhost/img:1", "localhost", "img", "1", ""},
		{"ghcr.io/a/b@sha256:abc", "ghcr.io", "a/b", "", "@sha256:abc"},
		{"quay.io/foo", "quay.io", "foo", "", ""},
	}
	for _, c := range cases {
		t.Run(c.ref, func(t *testing.T) {
			got := ParseImagesRepoSyncRef(c.ref)
			assert.Equal(t, c.host, got.Host)
			assert.Equal(t, c.path, got.Path)
			assert.Equal(t, c.tag, got.Tag)
			assert.Equal(t, c.digest, got.Digest)
			if c.digest == "" {
				expected := c.tag
				if expected == "" {
					expected = "latest"
				}
				assert.Equal(t, c.path+":"+expected, got.Reference())
			} else {
				assert.Equal(t, c.path+c.digest, got.Reference())
			}
		})
	}
}

func TestRewriteSourceForImagesRepoSync(t *testing.T) {
	cases := []struct {
		ref, proxy, want string
	}{
		{"nginx:1.25", "docker.1102345.xyz", "docker.1102345.xyz/library/nginx:1.25"},
		{"docker.io/library/nginx:1.25", "docker.1102345.xyz", "docker.1102345.xyz/library/nginx:1.25"},
		{"docker.io/bitnami/redis:7.0", "https://docker.1102345.xyz/", "docker.1102345.xyz/bitnami/redis:7.0"},
		{"index.docker.io/nginx", "docker.1102345.xyz", "docker.1102345.xyz/library/nginx:latest"},
		{"quay.io/x/y:1", "docker.1102345.xyz", "quay.io/x/y:1"},           // 非 Docker Hub 源不改写
		{"docker.1102345.xyz/library/nginx:1", "docker.1102345.xyz", "docker.1102345.xyz/library/nginx:1"}, // 已是代理地址
		{"nginx:1.25", "", "nginx:1.25"},                                  // 未配置代理：原样透传
		{" bitnami/redis:7.0 ", "", "bitnami/redis:7.0"},
		{"ghcr.io/a/b@sha256:abc", "docker.1102345.xyz", "ghcr.io/a/b@sha256:abc"},
	}
	for _, c := range cases {
		t.Run(c.ref+"|"+c.proxy, func(t *testing.T) {
			assert.Equal(t, c.want, RewriteSourceForImagesRepoSync(c.ref, c.proxy))
		})
	}
}

func TestBuildImagesRepoSyncTarget(t *testing.T) {
	const reg, ns = "reg.example.com", "mirror"
	cases := []struct {
		source, mode, want string
	}{
		{"gcr.io/k8s-staging/cluster-api/clusterctl:v1", "flat", "reg.example.com/mirror/clusterctl:v1"},
		{"gcr.io/k8s-staging/cluster-api/clusterctl:v1", "preserve_path", "reg.example.com/mirror/k8s-staging/cluster-api/clusterctl:v1"},
		{"gcr.io/k8s-staging/cluster-api/clusterctl:v1", "replace_host", "reg.example.com/k8s-staging/cluster-api/clusterctl:v1"},
		{"nginx:1.25", "flat", "reg.example.com/mirror/nginx:1.25"},
		{"nginx:1.25", "preserve_path", "reg.example.com/mirror/library/nginx:1.25"},
		{"nginx:1.25", "replace_host", "reg.example.com/library/nginx:1.25"},
		{"bitnami/redis:7.0", "replace_host", "reg.example.com/bitnami/redis:7.0"},
		{"nginx", "flat", "reg.example.com/mirror/nginx:latest"},
		{"ghcr.io/a/b@sha256:abc", "flat", "reg.example.com/mirror/b@sha256:abc"},
		{"ghcr.io/a/b@sha256:abc", "replace_host", "reg.example.com/a/b@sha256:abc"},
		{"nginx:1.25", "unknown", ""},
	}
	for _, c := range cases {
		t.Run(c.mode+"|"+c.source, func(t *testing.T) {
			assert.Equal(t, c.want, BuildImagesRepoSyncTarget(c.source, c.mode, reg, ns))
		})
	}
	// 仓库地址带协议与尾斜杠时规范化；无默认项目时退化为仅替换仓库地址
	assert.Equal(t, "reg.example.com/mirror/nginx:1.25", BuildImagesRepoSyncTarget("nginx:1.25", "flat", " https://reg.example.com/ ", "mirror"))
	assert.Equal(t, "reg.example.com/nginx:1.25", BuildImagesRepoSyncTarget("nginx:1.25", "flat", "reg.example.com", ""))
}

func TestImagesRepoSyncTerminalStatus(t *testing.T) {
	for _, s := range []string{"success", "failed", "canceled"} {
		assert.True(t, IsImagesRepoSyncTerminalStatus(s), s)
	}
	for _, s := range []string{"pending", "running", ""} {
		assert.False(t, IsImagesRepoSyncTerminalStatus(s), s)
	}
}

func TestImagesRepoSyncConfig_IsConfigured(t *testing.T) {
	assert.False(t, ImagesRepoSyncConfig{}.IsConfigured())
	assert.False(t, ImagesRepoSyncConfig{BaseURL: "http://x", Username: "u"}.IsConfigured())
	assert.True(t, ImagesRepoSyncConfig{BaseURL: "http://x", Username: "u", Password: "p"}.IsConfigured())
}

// SetImagesRepoSyncConfig/GetImagesRepoSyncConfig 走真实数据库：密码加密落库、空密码保留旧值
func TestConfigService_ImagesRepoSyncConfig_RoundTrip(t *testing.T) {
	db := newSvcTestDB(t)
	enc, err := NewEncryptionService(newSilentLogger())
	require.NoError(t, err)
	newCS := func() *ConfigService { return NewConfigService(db, enc, newSilentLogger()) }
	cs := newCS()

	assert.False(t, cs.GetImagesRepoSyncConfig().IsConfigured())

	require.NoError(t, cs.SetImagesRepoSyncConfig(ImagesRepoSyncConfig{
		BaseURL: " http://192.168.0.15:8081 ", Username: " admin ", Password: "secret", DockerHubProxy: "docker.1102345.xyz",
	}))
	got := newCS().GetImagesRepoSyncConfig()
	assert.Equal(t, "http://192.168.0.15:8081", got.BaseURL)
	assert.Equal(t, "admin", got.Username)
	assert.Equal(t, "secret", got.Password)
	assert.Equal(t, "docker.1102345.xyz", got.DockerHubProxy)
	assert.Equal(t, ImagesRepoSyncDefaultArch, got.DefaultArch) // 未指定时回落默认架构
	assert.True(t, got.IsConfigured())

	// 密码在库中为密文
	var stored models.SystemConfig
	require.NoError(t, db.Where("config_key = ?", ImagesRepoSyncKeyPassword).First(&stored).Error)
	assert.NotEqual(t, "secret", stored.ConfigValue)
	assert.True(t, stored.IsEncrypted)

	// 再次保存且密码留空：保留旧密码；代理域名允许清空
	require.NoError(t, cs.SetImagesRepoSyncConfig(ImagesRepoSyncConfig{
		BaseURL: "http://192.168.0.15:8081", Username: "admin", Password: "", DefaultArch: "amd64",
	}))
	got = newCS().GetImagesRepoSyncConfig()
	assert.Equal(t, "secret", got.Password)
	assert.Equal(t, "", got.DockerHubProxy)
	assert.Equal(t, "amd64", got.DefaultArch)
}
