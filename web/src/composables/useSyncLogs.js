import { ref, onUnmounted } from 'vue'
import { syncAPI } from '@/api'

// 同步任务日志：每轮整表刷新（服务端重连后日志会被整体替换，行 ID 会变，
// 增量追加会出现新旧混杂），单轮内按 has_more 翻页拉齐。任务运行期间定时刷新，
// 调用方通过 isDone 回调告知任务是否已结束，结束后再刷新一次即停止轮询。
export function useSyncLogs({ interval = 3000, maxPages = 20 } = {}) {
  const lines = ref([])
  const lastId = ref(0)
  const loading = ref(false)
  const error = ref(null)
  const taskId = ref(null)
  const polling = ref(false)

  let timer = null

  const fetchPage = async (afterId) => {
    const res = await syncAPI.getSyncLogs(taskId.value, { after_id: afterId, limit: 500 })
    return res?.status === 'success' ? res : { lines: [], last_id: afterId, has_more: false }
  }

  // 整表刷新：从头翻页拉齐全部日志
  const refresh = async () => {
    if (!taskId.value) return
    loading.value = true
    try {
      const collected = []
      let afterId = 0
      let hasMore = false
      let pages = 0
      do {
        const page = await fetchPage(afterId)
        collected.push(...(page.lines || []))
        afterId = page.last_id || afterId
        hasMore = !!page.has_more
        pages++
      } while (hasMore && pages < maxPages)
      lines.value = collected
      lastId.value = afterId
      error.value = null
    } catch (e) {
      error.value = e
    } finally {
      loading.value = false
    }
  }

  const stopTimer = () => {
    if (timer) clearInterval(timer)
    timer = null
    polling.value = false
  }

  const start = (id, { isDone } = {}) => {
    stop()
    taskId.value = id
    polling.value = true
    refresh()
    timer = setInterval(async () => {
      if (isDone?.()) {
        await refresh()
        stopTimer()
        return
      }
      refresh()
    }, interval)
  }

  const stop = () => {
    stopTimer()
    taskId.value = null
    lines.value = []
    lastId.value = 0
    error.value = null
  }

  onUnmounted(stopTimer)

  return { lines, lastId, loading, error, taskId, polling, start, stop, refresh }
}
