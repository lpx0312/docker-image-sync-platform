package handlers

import (
	"net/http"
	"testing"

	"docker-image-sync-platform/internal/models"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 覆盖系统配置接口对 amd64arm64 的接受与拒绝路径（此前放在 sync_irs_test.go 中的用例只覆盖 riscv 被拒）
func TestConfigHandler_ImagesRepoSyncConfig_DefaultArchAMD64ARM64(t *testing.T) {
	db := newTestDB(t)
	withGlobalDB(t, db)
	r, cs := irsConfigRouter(t, db)

	w, _ := hPerformJSON(t, r, http.MethodPut, "/config/images-repo-sync",
		`{"base_url":"http://irs.test","username":"u","password":"p","default_arch":"amd64arm64"}`, nil)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, models.SyncArchAMD64ARM64, cs.GetImagesRepoSyncConfig().DefaultArch)

	// 非法值仍被拒绝，且错误文案列出了新的取值
	w, m := hPerformJSON(t, r, http.MethodPut, "/config/images-repo-sync",
		`{"base_url":"http://irs.test","username":"u","password":"p","default_arch":"amd64-arm64"}`, nil)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, m["message"], "amd64arm64")
}
