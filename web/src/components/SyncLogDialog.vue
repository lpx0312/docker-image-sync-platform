<!--
  同步任务日志对话框

  功能说明：
  - 展示接口同步（images-repo-sync）任务的逐行同步日志
  - 任务运行期间定时刷新并自动滚动到底部，任务结束后停止刷新
  - 支持手动刷新与复制全部日志
-->
<template>
  <el-dialog
    v-model="visible"
    title="同步日志"
    width="760px"
    top="6vh"
    destroy-on-close
    @closed="handleClosed"
  >
    <div class="log-toolbar">
      <div class="log-meta">
        <span class="cell-mono">任务 {{ taskId || '-' }}</span>
        <el-tag v-if="isRunning" type="warning" size="small" round>
          <span class="status-dot pulsing"></span>
          同步进行中，日志实时刷新
        </el-tag>
        <el-tag v-else type="info" size="small" round>任务已结束</el-tag>
      </div>
      <div class="log-actions">
        <el-button size="small" text type="primary" @click="refresh" :loading="logs.loading">
          刷新
        </el-button>
        <el-button size="small" text type="primary" @click="copyAll" :disabled="lines.length === 0">
          复制全部
        </el-button>
      </div>
    </div>

    <el-alert
      v-if="error"
      type="error"
      :closable="false"
      show-icon
      title="日志加载失败"
      :description="error?.response?.data?.error || error?.message"
      class="log-alert"
    />

    <div ref="scrollRef" class="log-view" v-loading="logs.loading && lines.length === 0">
      <template v-if="lines.length">
        <div
          v-for="line in lines"
          :key="line.id"
          class="log-line"
          :class="`log-${line.event}`"
        >
          <span class="log-time">{{ formatLogTime(line.time) }}</span>
          <span class="log-event">{{ eventText(line.event) }}</span>
          <span v-if="line.source_ref" class="log-ref cell-mono">{{ line.source_ref }}</span>
          <span class="log-message">{{ line.message || fallbackMessage(line) }}</span>
        </div>
      </template>
      <div v-else-if="!loading" class="log-empty">
        暂无日志{{ isRunning ? '，等待同步服务输出…' : '' }}
      </div>
    </div>
  </el-dialog>
</template>

<script setup>
import { ref, computed, nextTick, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { useDialogModel } from '@/composables/useDialogModel'
import { useSyncLogs } from '@/composables/useSyncLogs'
import { copyToClipboard } from '@/utils/clipboard'
import { formatTime } from '@/utils/format'

const props = defineProps({
  modelValue: { type: Boolean, default: false },
  taskId: { type: String, default: '' },
  // 任务的当前状态（pending / running / 终态），用于决定是否继续轮询
  taskStatus: { type: String, default: '' }
})

const emit = defineEmits(['update:modelValue'])

const isRunning = computed(() => props.taskStatus === 'pending' || props.taskStatus === 'running')
const isDone = () => !isRunning.value

const scrollRef = ref(null)
const logs = useSyncLogs({ interval: 3000 })
// 解构为顶层 ref，模板中自动解包
const { lines, loading, error } = logs

const visible = useDialogModel(props, emit, () => {
  if (props.taskId) {
    logs.start(props.taskId, { isDone })
  }
})

// 对话框可能在挂载时就已经是打开状态
if (props.modelValue && props.taskId) {
  logs.start(props.taskId, { isDone })
}

const eventTextMap = {
  snapshot: '快照',
  task_started: '任务开始',
  item_started: '开始',
  item_progress: '进度',
  item_success: '成功',
  item_failed: '失败',
  task_finished: '任务结束',
  log: '日志'
}

const eventText = (event) => eventTextMap[event] || event || '日志'

const fallbackMessage = (line) => {
  if (line.event === 'item_success') {
    return `同步成功${line.target_ref ? ` → ${line.target_ref}` : ''}`
  }
  if (line.event === 'task_started') {
    return '同步任务已开始'
  }
  if (line.event === 'task_finished') {
    return '同步任务已结束'
  }
  return ''
}

// 服务端时间可能带时区且无时区标识，这里只取时分秒
const formatLogTime = (time) => {
  if (!time) return ''
  const formatted = formatTime(time, 'HH:mm:ss')
  return formatted === 'Invalid Date' ? '' : formatted
}

const refresh = () => logs.refresh()

const copyAll = async () => {
  const text = lines
    .map((line) => `[${formatLogTime(line.time)}] [${eventText(line.event)}] ${line.source_ref ? line.source_ref + ' ' : ''}${line.message || fallbackMessage(line)}`)
    .join('\n')
  const ok = await copyToClipboard(text)
  if (ok) {
    ElMessage.success('日志已复制到剪贴板')
  } else {
    ElMessage.error('复制失败')
  }
}

const handleClosed = () => {
  logs.stop()
}

// 任务从未结束变为结束时，再拉一次最终日志
watch(isRunning, (running, wasRunning) => {
  if (wasRunning && !running) {
    logs.refresh()
  }
})

// 新日志到达时自动滚动到底部
watch(() => lines.length, async () => {
  await nextTick()
  const el = scrollRef.value
  if (el) {
    el.scrollTop = el.scrollHeight
  }
})
</script>

<style scoped>
.log-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 8px;
  gap: 12px;
}

.log-meta {
  display: flex;
  align-items: center;
  gap: 10px;
  font-size: 13px;
  color: #606266;
}

.log-actions {
  display: flex;
  gap: 4px;
}

.log-alert {
  margin-bottom: 8px;
}

.log-view {
  height: 52vh;
  overflow: auto;
  padding: 10px 12px;
  background: #1e1e1e;
  color: #d4d4d4;
  border-radius: 6px;
  font-family: Consolas, Monaco, 'Courier New', monospace;
  font-size: 12px;
  line-height: 1.6;
}

.log-line {
  display: flex;
  gap: 8px;
  white-space: pre-wrap;
  word-break: break-all;
}

.log-time {
  color: #858585;
  flex-shrink: 0;
}

.log-event {
  flex-shrink: 0;
  color: #9cdcfe;
}

.log-ref {
  color: #ce9178;
  flex-shrink: 0;
  max-width: 40%;
  overflow: hidden;
  text-overflow: ellipsis;
}

.log-message {
  flex: 1;
}

.log-item_success .log-event {
  color: #b5cea8;
}

.log-item_failed .log-event,
.log-item_failed .log-message {
  color: #f48771;
}

.log-task_finished .log-event {
  color: #dcdcaa;
}

.log-empty {
  color: #858585;
  text-align: center;
  padding: 40px 0;
}

.cell-mono {
  font-family: Consolas, Monaco, 'Courier New', monospace;
}

.status-dot.pulsing {
  display: inline-block;
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: currentColor;
  margin-right: 4px;
  animation: irs-log-pulse 1.2s ease-in-out infinite;
}

@keyframes irs-log-pulse {
  0%, 100% { opacity: 1; }
  50% { opacity: 0.3; }
}
</style>
