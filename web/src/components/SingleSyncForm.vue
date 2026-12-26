<!--
  单个镜像同步表单组件
  
  功能说明：
  - 提供单个Docker镜像的同步配置界面
  - 支持源镜像地址输入和验证
  - 支持 ACR 仓库归属提示与自动预选
  - 支持同步说明描述
  - 集成表单验证和提交处理
-->
<template>
  <div class="single-sync-form">
    <el-form 
      ref="syncFormRef" 
      :model="syncForm" 
      :rules="syncRules" 
      label-width="120px"
    >
      <el-form-item label="同步方式">
        <el-radio-group v-model="syncForm.engine" @change="handleEngineChange">
          <el-radio value="github_actions">GitHub Actions</el-radio>
          <el-tooltip
            :disabled="engines.images_repo_sync?.available"
            content="请先在「系统配置 → 接口同步服务」中配置服务地址与账号"
            placement="top"
          >
            <el-radio value="images_repo_sync" :disabled="!engines.images_repo_sync?.available">
              接口同步
            </el-radio>
          </el-tooltip>
        </el-radio-group>
        <div class="form-tip">
          接口同步由内网 images-repo-sync 服务经 Docker Hub 代理拉取镜像并直接推送到目标仓库，速度更快；可查看逐行同步日志
        </div>
      </el-form-item>

      <el-form-item label="目标仓库">
        <el-select
          v-model="selectedAcrId"
          :placeholder="isIrsEngine ? '接口同步必须选择目标仓库' : '选择目标镜像仓库'"
          style="width: 100%"
          @change="handleAcrChange"
        >
          <el-option
            v-for="item in acrList"
            :key="item.id"
            :label="getAcrLabel(item)"
            :value="item.id"
            :disabled="isAcrOptionDisabled(item.id)"
          />
        </el-select>
      </el-form-item>

      <template v-if="isIrsEngine">
        <el-form-item label="同步类型" required>
          <el-select v-model="syncForm.syncMode" placeholder="选择目标镜像的路径规则" style="width: 100%">
            <el-option
              v-for="opt in syncModeOptions"
              :key="opt.value"
              :label="opt.label"
              :value="opt.value"
            >
              <span>{{ opt.label }}</span>
              <span class="option-hint">{{ opt.hint }}</span>
            </el-option>
          </el-select>
          <div v-if="irsModeWarning" class="irs-mode-warning">{{ irsModeWarning }}</div>
        </el-form-item>

        <el-form-item label="架构">
          <el-select v-model="syncForm.arch" style="width: 100%">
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
          <div class="form-tip">{{ getSyncArchHint(syncForm.arch) }}</div>
        </el-form-item>
      </template>

      <div v-if="forceOverrideWarning" class="force-override-warning">
        {{ forceOverrideWarning }}
      </div>

      <el-form-item label="源镜像地址" prop="sourceImage">
        <el-input
          v-model="syncForm.sourceImage"
          placeholder="例如: nginx:latest 或 docker.io/library/nginx:latest"
          clearable
          @input="debouncedSuggestAcr"
        />
        <div class="form-tip">
          支持Docker Hub、Quay.io等公共镜像仓库的镜像
        </div>
        <div v-if="isIrsEngine && targetPreview" class="form-tip target-preview">
          预计目标地址：<span class="cell-mono">{{ targetPreview }}</span>
        </div>
      </el-form-item>

      <el-form-item label="同步说明" prop="description">
        <el-input
          v-model="syncForm.description"
          type="textarea"
          :rows="3"
          placeholder="可选：描述此次同步的目的或说明"
          maxlength="500"
          show-word-limit
        />
      </el-form-item>

      <el-form-item>
        <el-button 
          type="primary" 
          @click="submitSync" 
          :loading="syncStore.loading"
        >
          <el-icon><Upload /></el-icon>
          开始同步
        </el-button>
        <el-button @click="resetForm">
          <el-icon><RefreshLeft /></el-icon>
          重置
        </el-button>
      </el-form-item>
    </el-form>
  </div>
</template>

<script setup>
import { ref, reactive, computed, watch, onMounted } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { Upload, RefreshLeft } from '@element-plus/icons-vue'
import { useSyncStore } from '@/stores/sync'
import { acrRegistryAPI, syncAPI } from '@/api'
import { useDebouncedCallback } from '@/composables/useDebouncedCallback'
import { syncModeOptions, syncArchOptions, getSyncArchHint } from '@/utils/status'

const emit = defineEmits(['success'])

const syncStore = useSyncStore()
const syncFormRef = ref()

const acrList = ref([])
const quotaMap = ref({})
const selectedAcrId = ref(null)
const currentAffinity = ref(null)
const userChangedAcr = ref(false)

// 可用的同步方式：images_repo_sync 需要先在系统配置中配置服务地址与账号
const engines = ref({ github_actions: { available: true }, images_repo_sync: { available: false } })
const targetPreview = ref('')


const syncForm = reactive({
  sourceImage: '',
  description: '',
  engine: 'github_actions',
  syncMode: 'flat',
  arch: 'all'
})

const isIrsEngine = computed(() => syncForm.engine === 'images_repo_sync')

const selectedAcrRegistryType = computed(() => {
  const acr = acrList.value.find(item => item.id === selectedAcrId.value)
  return acr?.registry_type || ''
})

// 阿里云 ACR 的仓库名称不支持 /（嵌套路径）；保持源项目路径 / 仅替换仓库地址会生成
// 多级仓库名（如 lpx03/library/nginx），推送时会被 ACR 拒绝（requested access to the resource is denied）
const irsModeWarning = computed(() => {
  if (!isIrsEngine.value || syncForm.syncMode === 'flat' || selectedAcrRegistryType.value !== 'acr') {
    return ''
  }
  const label = syncModeOptions.find(opt => opt.value === syncForm.syncMode)?.label || syncForm.syncMode
  return `阿里云 ACR 不支持带 / 的多级仓库名，「${label}」模式生成的目标地址会被 ACR 拒绝；ACR 目标请使用「单一项目（扁平）」，或改用支持嵌套仓库名的目标仓库（如 Harbor）`
})

const loadEngines = async () => {
  try {
    const response = await syncAPI.getSyncEngines()
    if (response?.status === 'success' && response.data) {
      engines.value = {
        github_actions: response.data.github_actions || { available: true },
        images_repo_sync: response.data.images_repo_sync || { available: false }
      }
      // 默认架构跟随服务端配置
      syncForm.arch = engines.value.images_repo_sync.default_arch || 'amd64arm64'
    }
  } catch (error) {
    console.error('加载同步方式失败:', error)
  }
}

const handleEngineChange = () => {
  targetPreview.value = ''
  if (isIrsEngine.value && !selectedAcrId.value) {
    const defaultAcr = acrList.value.find(item => item.is_default)
    selectedAcrId.value = defaultAcr ? defaultAcr.id : null
  }
}

const imagePattern = /^[a-zA-Z0-9._/-]+:[a-zA-Z0-9._-]+$/

// 预计目标地址：交由服务端按同步类型计算，避免前后端规则不一致
const loadTargetPreview = async () => {
  const image = syncForm.sourceImage.trim()
  if (!isIrsEngine.value || !image || !imagePattern.test(image) || !selectedAcrId.value || !syncForm.syncMode) {
    targetPreview.value = ''
    return
  }
  try {
    const response = await syncAPI.getTargetPreview({
      image,
      mode: syncForm.syncMode,
      acr_registry_id: selectedAcrId.value
    })
    targetPreview.value = response?.target_ref || ''
  } catch (error) {
    console.error('获取目标地址预览失败:', error)
  }
}

const runTargetPreview = useDebouncedCallback(() => {
  loadTargetPreview()
}, 400)

watch([() => syncForm.sourceImage, syncForm.syncMode, selectedAcrId], () => {
  runTargetPreview()
})

const syncRules = {
  sourceImage: [
    { required: true, message: '请输入源镜像地址', trigger: 'blur' },
    { 
      pattern: /^[a-zA-Z0-9._/-]+:[a-zA-Z0-9._-]+$/, 
      message: '请输入有效的镜像地址格式', 
      trigger: 'blur' 
    }
  ]
}

const getAcrNamespace = (acrId) => {
  const acr = acrList.value.find(item => item.id === acrId)
  return acr?.alias || acr?.namespace || `ID:${acrId}`
}

const forceOverrideWarning = computed(() => {
  if (!currentAffinity.value?.has_affinity || !userChangedAcr.value) {
    return ''
  }
  if (selectedAcrId.value === currentAffinity.value.acr_registry_id) {
    return ''
  }
  const forcedNamespace = getAcrNamespace(selectedAcrId.value)
  return `仓库「${currentAffinity.value.repository_name}」已归属镜像仓库「${currentAffinity.value.acr_alias || currentAffinity.value.acr_namespace}」，但强制选择了其他仓库[${forcedNamespace}]`
})

const getAcrLabel = (item) => {
  const typeText = (t) => ({ acr: ' · ACR', swr: ' · SWR', ccr: ' · CCR', harbor: ' · Harbor', generic: ' · Registry' }[t] || '')
  const name = item.alias || item.namespace
  const quota = quotaMap.value[item.id]
  if (quota) {
    const quotaText = quota.repo_quota > 0 ? `${quota.repo_count}/${quota.repo_quota}` : `${quota.repo_count}/不限`
    return `${name} (${quotaText})${typeText(item.registry_type)}`
  }
  return `${name}${typeText(item.registry_type)}`
}

const isAcrOptionDisabled = (acrId) => {
  const quota = quotaMap.value[acrId]
  if (!quota?.is_full) {
    return false
  }
  return !(currentAffinity.value?.has_affinity && currentAffinity.value.acr_registry_id === acrId)
}

const loadAcrData = async () => {
  try {
    const [acrResponse, quotaResponse] = await Promise.all([
      acrRegistryAPI.getAll(),
      acrRegistryAPI.getQuotaSummary(),
    ])

    if (acrResponse?.status === 'success') {
      acrList.value = acrResponse.data || []
      if (!selectedAcrId.value) {
        const defaultAcr = acrList.value.find(item => item.is_default)
        if (defaultAcr) {
          selectedAcrId.value = defaultAcr.id
        }
      }
    }

    if (quotaResponse?.status === 'success') {
      const map = {}
      for (const item of quotaResponse.data || []) {
        map[item.acr_registry_id] = item
      }
      quotaMap.value = map
    }
  } catch (error) {
    console.error('加载 ACR 列表失败:', error)
  }
}

const applySuggestion = (data) => {
  currentAffinity.value = data?.affinity || null

  if (!userChangedAcr.value && data?.suggested_acr_id) {
    selectedAcrId.value = data.suggested_acr_id
  }
}

const suggestAcrForInput = async () => {
  const image = syncForm.sourceImage.trim()
  if (!image || !/^[a-zA-Z0-9._/-]+:[a-zA-Z0-9._-]+$/.test(image)) {
    currentAffinity.value = null
    return
  }

  try {
    const response = await syncAPI.suggestAcr(image)
    if (response?.status === 'success') {
      const quotaSummary = response.data?.quota_summary || []
      const map = { ...quotaMap.value }
      for (const item of quotaSummary) {
        map[item.acr_registry_id] = item
      }
      quotaMap.value = map
      applySuggestion(response.data)
    }
  } catch (error) {
    console.error('查询 ACR 建议失败:', error)
  }
}

const runSuggestAcr = useDebouncedCallback(() => {
  suggestAcrForInput()
}, 500)

const debouncedSuggestAcr = () => {
  userChangedAcr.value = false
  runSuggestAcr()
}

const handleAcrChange = () => {
  userChangedAcr.value = true
}

onMounted(() => {
  loadAcrData()
  loadEngines()
})


const submitSync = async () => {
  try {
    await syncFormRef.value.validate()

    if (forceOverrideWarning.value) {
      await ElMessageBox.confirm(
        forceOverrideWarning.value + '。确定仍要同步到当前所选 ACR 吗？',
        'ACR 归属风险确认',
        {
          confirmButtonText: '确认风险并继续',
          cancelButtonText: '取消',
          type: 'warning',
        }
      )
    }
    
    if (isIrsEngine.value && !selectedAcrId.value) {
      ElMessage.warning('接口同步必须选择目标仓库')
      return
    }
    if (isIrsEngine.value && !syncForm.syncMode) {
      ElMessage.warning('请选择同步类型')
      return
    }

    const syncData = {
      images: [syncForm.sourceImage],
      description: syncForm.description,
      acr_registry_id: selectedAcrId.value
    }
    if (isIrsEngine.value) {
      syncData.engine = syncForm.engine
      syncData.sync_mode = syncForm.syncMode
      syncData.architecture = syncForm.arch
    }
    
    await syncStore.submitSync(syncData)
    ElMessage.success(isIrsEngine.value ? '接口同步任务已提交' : '同步任务已提交')
    emit('success', syncStore.currentTask)
  } catch (error) {
    if (error === 'cancel' || error?.message === 'cancel') {
      return
    }
    console.error('Submit sync error:', error)
    if (error.errors) {
      return
    }
    ElMessage.error('提交同步任务失败')
  }
}

const resetForm = () => {
  syncFormRef.value.resetFields()
  Object.assign(syncForm, {
    sourceImage: '',
    description: '',
    engine: 'github_actions',
    syncMode: 'flat',
    arch: engines.value.images_repo_sync?.default_arch || 'amd64arm64'
  })
  targetPreview.value = ''
  userChangedAcr.value = false
  currentAffinity.value = null
  const defaultAcr = acrList.value.find(item => item.is_default)
  selectedAcrId.value = defaultAcr ? defaultAcr.id : null
}
</script>

<style scoped>
.single-sync-form {
  width: 100%;
}

.form-tip {
  font-size: 12px;
  color: #909399;
  margin-top: 4px;
}

.target-preview {
  color: #606266;
}

.irs-mode-warning {
  color: #e6a23c;
  font-size: 12px;
  line-height: 1.5;
  margin-top: 4px;
}

.cell-mono {
  font-family: Consolas, Monaco, 'Courier New', monospace;
}

.option-hint {
  float: right;
  font-size: 12px;
  color: #909399;
  margin-left: 16px;
}

.force-override-warning {
  margin: -8px 0 16px 120px;
  color: #f56c6c;
  font-size: 13px;
  line-height: 1.5;
}
</style>
