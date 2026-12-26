<!--
  接口同步服务（images-repo-sync）连接配置表单

  功能说明：
  - 维护接口同步引擎调用内网 images-repo-sync 所需的连接信息
  - 密码加密存于数据库，回显以 *** 占位，未修改时无需重新输入
  - 支持保存前测试连接（健康检查 + 登录）
-->
<template>
  <div class="irs-config-container">
    <el-card class="config-card" shadow="hover">
      <template #header>
        <div class="card-header">
          <el-icon class="header-icon"><Link /></el-icon>
          <span class="header-title">接口同步服务</span>
          <div class="header-actions">
            <el-button
              size="small"
              @click="testConnection"
              :loading="testing"
              :disabled="loading"
            >
              测试连接
            </el-button>
            <el-button
              type="success"
              size="small"
              @click="saveConfig"
              :loading="saving"
              :disabled="loading"
            >
              保存配置
            </el-button>
          </div>
        </div>
      </template>

      <el-alert
        v-if="!form.base_url"
        type="info"
        :closable="false"
        show-icon
        title="未配置接口同步服务"
        description="填写内网 images-repo-sync 的地址与账号后，同步页即可选择「接口同步」方式，由内网服务经 Docker Hub 代理拉取镜像并直接推送到目标仓库。"
        class="irs-alert"
      />

      <el-form :model="form" label-width="140px" :disabled="loading">
        <el-form-item label="服务地址" required>
          <el-input
            v-model="form.base_url"
            placeholder="例如：http://192.168.0.15:8081"
          />
          <div class="form-tip">
            images-repo-sync 的访问地址，也是任务日志链接的跳转目标
          </div>
        </el-form-item>

        <el-form-item label="用户名" required>
          <el-input v-model="form.username" placeholder="登录用户名" />
        </el-form-item>

        <el-form-item label="密码" required>
          <el-input
            v-model="form.password"
            type="password"
            placeholder="登录密码"
            show-password
          />
          <div class="form-tip">
            已保存的密码以 *** 显示；不修改密码时保持原样即可
          </div>
        </el-form-item>

        <el-form-item label="Docker Hub 代理">
          <el-input
            v-model="form.docker_hub_proxy"
            placeholder="例如：docker.1102345.xyz"
            clearable
          />
          <div class="form-tip">
            同步 Docker Hub 镜像时，源地址会被改写为经该代理域名拉取；留空则直接从 docker.io 拉取。非 Docker Hub 源不受影响
          </div>
        </el-form-item>

        <el-form-item label="默认架构">
          <el-select v-model="form.default_arch" style="width: 100%">
            <el-option
              v-for="opt in syncArchOptions"
              :key="opt.value"
              :label="opt.label"
              :value="opt.value"
            >
              <span>{{ opt.label }}</span>
              <span class="option-hint">{{ getSyncArchHint(opt.value) }}</span>
            </el-option>
          </el-select>
          <div class="form-tip">
            同步页未指定架构时使用。<template v-if="form.default_arch">{{ getSyncArchHint(form.default_arch) }}。</template>
          </div>
        </el-form-item>
      </el-form>

      <div v-if="connectionStatus" class="connection-status">
        <el-alert
          :title="connectionStatus.title"
          :type="connectionStatus.type"
          :description="connectionStatus.message"
          show-icon
          :closable="false"
        />
      </div>
    </el-card>
  </div>
</template>

<script setup>
import { ref, reactive, onMounted } from 'vue'
import { ElMessage } from 'element-plus'
import { Link } from '@element-plus/icons-vue'
import { systemAPI } from '@/api'
import { syncArchOptions, getSyncArchHint } from '@/utils/status'

const loading = ref(false)
const saving = ref(false)
const testing = ref(false)
const connectionStatus = ref(null)

const form = reactive({
  base_url: '',
  username: '',
  password: '',
  docker_hub_proxy: '',
  default_arch: 'amd64arm64'
})

const loadConfig = async () => {
  loading.value = true
  try {
    const response = await systemAPI.getImagesRepoSyncConfig()
    if (response?.status === 'success' && response.data) {
      Object.assign(form, {
        base_url: response.data.base_url || '',
        username: response.data.username || '',
        password: response.data.password || '',
        docker_hub_proxy: response.data.docker_hub_proxy || '',
        default_arch: response.data.default_arch || 'amd64arm64'
      })
    }
  } catch (error) {
    console.error('加载接口同步服务配置失败:', error)
  } finally {
    loading.value = false
  }
}

// 密码框仍显示 *** 占位时视为未修改，提交空值由后端保留旧密码
const payload = () => ({
  base_url: form.base_url.trim(),
  username: form.username.trim(),
  password: form.password === '***' ? '' : form.password,
  docker_hub_proxy: form.docker_hub_proxy.trim(),
  default_arch: form.default_arch
})

const validateForm = () => {
  if (!form.base_url.trim() || !form.username.trim()) {
    ElMessage.warning('请填写服务地址和用户名')
    return false
  }
  return true
}

const testConnection = async () => {
  if (!validateForm()) return
  testing.value = true
  connectionStatus.value = null
  try {
    // 密码留空时由后端使用已保存的密码，便于「先保存再测试」
    const response = await systemAPI.testImagesRepoSyncConnection(payload())
    connectionStatus.value = {
      title: '连接成功',
      type: 'success',
      message: '服务可达，账号验证通过'
    }
    ElMessage.success(response?.message || '接口同步服务连接成功')
  } catch (error) {
    connectionStatus.value = {
      title: '连接失败',
      type: 'error',
      message: error?.response?.data?.error || error?.message || '无法连接接口同步服务'
    }
  } finally {
    testing.value = false
  }
}

const saveConfig = async () => {
  if (!validateForm()) return
  if (!form.password) {
    ElMessage.warning('请填写登录密码')
    return
  }
  saving.value = true
  try {
    await systemAPI.updateImagesRepoSyncConfig(payload())
    ElMessage.success('接口同步服务配置已保存')
    connectionStatus.value = null
    await loadConfig()
  } catch (error) {
    console.error('保存接口同步服务配置失败:', error)
    ElMessage.error('保存接口同步服务配置失败')
  } finally {
    saving.value = false
  }
}

onMounted(() => {
  loadConfig()
})
</script>

<style scoped>
.irs-config-container {
  width: 100%;
}

.config-card {
  margin-bottom: 20px;
}

.card-header {
  display: flex;
  align-items: center;
  gap: 8px;
}

.header-icon {
  font-size: 18px;
  color: var(--el-color-primary);
}

.header-title {
  font-weight: 600;
  flex: 1;
}

.header-actions {
  display: flex;
  gap: 8px;
}

.irs-alert {
  margin-bottom: 16px;
}

.form-tip {
  font-size: 12px;
  color: #909399;
  margin-top: 4px;
  line-height: 1.5;
}

.option-hint {
  float: right;
  font-size: 12px;
  color: #909399;
  margin-left: 16px;
}

.connection-status {
  margin-top: 12px;
}
</style>
