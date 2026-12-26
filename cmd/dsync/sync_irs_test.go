package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

func TestNormalizeEngineFlag(t *testing.T) {
	cases := []struct {
		in, want string
		wantErr  bool
	}{
		{"", "github_actions", false},
		{"github_actions", "github_actions", false},
		{"images_repo_sync", "images_repo_sync", false},
		{" irs ", "images_repo_sync", false},
		{"magic", "", true},
	}
	for _, c := range cases {
		got, err := normalizeEngineFlag(c.in)
		if (err != nil) != c.wantErr {
			t.Fatalf("%q: err = %v, wantErr %v", c.in, err, c.wantErr)
		}
		if got != c.want {
			t.Fatalf("%q: got %q, want %q", c.in, got, c.want)
		}
	}
}

func TestIsValidSyncMode(t *testing.T) {
	for _, m := range []string{"flat", "preserve_path", "replace_host"} {
		if !isValidSyncMode(m) {
			t.Errorf("%s 应为合法同步类型", m)
		}
	}
	for _, m := range []string{"", "FLAT", "whatever"} {
		if isValidSyncMode(m) {
			t.Errorf("%q 不应为合法同步类型", m)
		}
	}
}

// 接口同步：--engine irs 简写 + --mode 被写入提交请求；缺少 --acr / --mode 时在本地报错，不发请求
func TestSyncCommand_IRSEngineFlags(t *testing.T) {
	t.Run("提交体携带 engine 与 sync_mode", func(t *testing.T) {
		f, dir, cfgFile := setupLoggedIn(t)
		_, _, err := execCLI(t, dir, cfgFile, "sync", "nginx:1.25", "--engine", "irs", "--mode", "flat", "--acr", "ali", "--no-wait", "--force")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		reqs := f.RequestsFor("POST", "/api/v1/sync/submit")
		if len(reqs) != 1 {
			t.Fatalf("submit 请求数 = %d, want 1", len(reqs))
		}
		var body map[string]any
		if err := json.Unmarshal(reqs[0].Body, &body); err != nil {
			t.Fatalf("请求体不是 JSON: %v", err)
		}
		if body["engine"] != "images_repo_sync" || body["sync_mode"] != "flat" {
			t.Fatalf("engine/sync_mode = %v / %v", body["engine"], body["sync_mode"])
		}
	})

	t.Run("默认方式不带 engine 字段", func(t *testing.T) {
		f, dir, cfgFile := setupLoggedIn(t)
		if _, _, err := execCLI(t, dir, cfgFile, "sync", "nginx:1.25", "--acr", "ali", "--no-wait", "--force"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		reqs := f.RequestsFor("POST", "/api/v1/sync/submit")
		if len(reqs) != 1 || strings.Contains(string(reqs[0].Body), "images_repo_sync") {
			t.Fatalf("默认提交不应包含接口同步字段: %s", string(reqs[0].Body))
		}
	})

	invalid := []struct {
		name, args, wantErr string
	}{
		{"缺少目标仓库", "--engine irs --mode flat", "必须用 --acr 指定目标仓库"},
		{"缺少同步类型", "--engine irs --acr ali", "必须用 --mode 指定同步类型"},
		{"同步类型非法", "--engine irs --acr ali --mode whatever", "必须用 --mode 指定同步类型"},
		{"GitHub 方式不能带同步类型", "--acr ali --mode flat", "--mode 仅在 --engine images_repo_sync"},
		{"同步方式非法", "--engine magic --acr ali", "不支持的 --engine 取值"},
	}
	for _, c := range invalid {
		t.Run(c.name, func(t *testing.T) {
			f, dir, cfgFile := setupLoggedIn(t)
			_, stderr, err := execCLI(t, dir, cfgFile, append([]string{"sync", "nginx:1.25", "--no-wait"}, strings.Fields(c.args)...)...)
			if err == nil {
				t.Fatalf("应报错，stderr: %s", stderr)
			}
			if !strings.Contains(err.Error()+stderr, c.wantErr) {
				t.Fatalf("err = %v, stderr = %q, 应包含 %q", err, stderr, c.wantErr)
			}
			if f.HasRequest("POST", "/api/v1/sync/submit") {
				t.Fatal("参数校验失败时不应提交请求")
			}
		})
	}
}

// newLogsServer 模拟平台日志接口：按 after_id 返回下一页，并记录每次请求的查询参数
func newLogsServer(t *testing.T, pages []syncLogsResponse) (*httptest.Server, *[]url.Values) {
	t.Helper()
	var mu sync.Mutex
	var queries []url.Values
	call := 0
	srv := newJSONServerMux(map[string]http.HandlerFunc{
		"/api/v1/sync/logs/t1": func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			queries = append(queries, r.URL.Query())
			page := pages[call]
			if call < len(pages)-1 {
				call++
			}
			mu.Unlock()
			respondJSON(w, mustJSON(t, page))
		},
	})
	t.Cleanup(srv.Close)
	return srv, &queries
}

// 日志接口按 after_id 翻页拉齐
func TestFetchAllTaskLogs(t *testing.T) {
	srv, queries := newLogsServer(t, []syncLogsResponse{
		{Status: "success", TaskID: "t1", Lines: []syncLog{{ID: 1, Seq: 1, Event: "item_progress", Message: "Copying blob a"}}, LastID: 1, HasMore: true},
		{Status: "success", TaskID: "t1", Lines: []syncLog{{ID: 2, Seq: 2, Event: "item_progress", Message: "Copying blob b"}}, LastID: 2, HasMore: false},
	})

	logs, err := fetchAllTaskLogs(newTestClient(srv.URL), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 2 || logs[0].Message != "Copying blob a" || logs[1].Message != "Copying blob b" {
		t.Fatalf("logs = %+v", logs)
	}
	if len(*queries) != 2 || (*queries)[0].Get("after_id") != "0" || (*queries)[1].Get("after_id") != "1" {
		t.Fatalf("分页参数不正确: %+v", *queries)
	}

	t.Run("接口错误", func(t *testing.T) {
		errSrv := newErrServer()
		defer errSrv.Close()
		if _, err := fetchAllTaskLogs(newTestClient(errSrv.URL), "t1"); err == nil {
			t.Error("应报错")
		}
	})
}

func TestTaskLogsCommand(t *testing.T) {
	// 命令行需要已登录的配置；日志接口不校验鉴权，直接指向日志模拟服务
	setup := func(t *testing.T, page syncLogsResponse) (string, string) {
		t.Helper()
		srv, _ := newLogsServer(t, []syncLogsResponse{page})
		dir, cfgFile := isolatedConfigPaths(t)
		writeConfigFile(t, cfgFile, &Config{Server: srv.URL, Username: "admin", Password: "pass", Token: "tok"})
		return dir, cfgFile
	}

	t.Run("文本输出逐行日志", func(t *testing.T) {
		dir, cfgFile := setup(t, syncLogsResponse{Status: "success", TaskID: "t1",
			Lines: []syncLog{{ID: 1, Event: "item_progress", SourceRef: "docker.1102345.xyz/library/nginx:1.25", Message: "Copying blob"},
				{ID: 2, Event: "item_success", TargetRef: "reg/lpx03/nginx:1.25"}},
			LastID: 2})
		stdout, _, err := execCLI(t, dir, cfgFile, "task", "logs", "t1")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"[item_progress] docker.1102345.xyz/library/nginx:1.25 Copying blob", "[item_success]  同步成功 reg/lpx03/nginx:1.25"} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("stdout 应包含 %q:\n%s", want, stdout)
			}
		}
	})

	t.Run("JSON 输出日志数组", func(t *testing.T) {
		dir, cfgFile := setup(t, syncLogsResponse{Status: "success", TaskID: "t1", Lines: []syncLog{{ID: 1, Event: "log", Message: "x"}}, LastID: 1})
		stdout, _, err := execCLI(t, dir, cfgFile, "--json", "task", "logs", "t1")
		if err != nil {
			t.Fatal(err)
		}
		var got []syncLog
		if err := json.Unmarshal([]byte(stdout), &got); err != nil {
			t.Fatalf("stdout 不是 JSON 数组: %v\n%s", err, stdout)
		}
		if len(got) != 1 || got[0].Message != "x" {
			t.Fatalf("got = %+v", got)
		}
	})

	t.Run("没有日志", func(t *testing.T) {
		dir, cfgFile := setup(t, syncLogsResponse{Status: "success", TaskID: "t1"})
		stdout, _, err := execCLI(t, dir, cfgFile, "task", "logs", "t1")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stdout, "暂无日志") {
			t.Fatalf("stdout = %q", stdout)
		}
	})
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
