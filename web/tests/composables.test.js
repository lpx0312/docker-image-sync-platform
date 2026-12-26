import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { mount, enableAutoUnmount } from '@vue/test-utils'
import { defineComponent, ref, nextTick } from 'vue'
import { useDebouncedCallback } from '@/composables/useDebouncedCallback'
import { useDialogModel } from '@/composables/useDialogModel'
import { useResultReport } from '@/composables/useResultReport'
import { useSyncLogs } from '@/composables/useSyncLogs'
import { syncAPI } from '@/api'

vi.mock('@/api', () => ({
  syncAPI: { getSyncLogs: vi.fn() }
}))

enableAutoUnmount(afterEach)

describe('useDebouncedCallback', () => {
  beforeEach(() => vi.useFakeTimers())
  afterEach(() => vi.useRealTimers())

  function mountWith(composable) {
    let result
    const Comp = defineComponent({
      setup() {
        result = composable()
        return () => null
      }
    })
    mount(Comp)
    return result
  }

  it('delay 内多次调用只触发最后一次', () => {
    const fn = vi.fn()
    const wrapped = mountWith(() => useDebouncedCallback(fn, 100))
    wrapped('a')
    wrapped('b')
    wrapped('c')
    expect(fn).not.toHaveBeenCalled()
    vi.advanceTimersByTime(100)
    expect(fn).toHaveBeenCalledTimes(1)
    expect(fn).toHaveBeenCalledWith('c')
  })

  it('cancel 后不再触发', () => {
    const fn = vi.fn()
    const wrapped = mountWith(() => useDebouncedCallback(fn, 100))
    wrapped()
    wrapped.cancel()
    vi.advanceTimersByTime(200)
    expect(fn).not.toHaveBeenCalled()
  })

  it('cancel 后可再次使用', () => {
    const fn = vi.fn()
    const wrapped = mountWith(() => useDebouncedCallback(fn, 100))
    wrapped()
    wrapped.cancel()
    wrapped('again')
    vi.advanceTimersByTime(100)
    expect(fn).toHaveBeenCalledWith('again')
  })

  it('组件卸载自动取消', () => {
    const fn = vi.fn()
    const Comp = defineComponent({
      setup() {
        const wrapped = useDebouncedCallback(fn, 100)
        wrapped()
        return () => null
      }
    })
    const w = mount(Comp)
    w.unmount()
    vi.advanceTimersByTime(200)
    expect(fn).not.toHaveBeenCalled()
  })
})

describe('useDialogModel', () => {
  function mountDialog(onOpen) {
    let visible, emit
    const Comp = defineComponent({
      props: ['modelValue'],
      emits: ['update:modelValue'],
      setup(props, ctx) {
        emit = ctx.emit
        visible = useDialogModel(props, ctx.emit, onOpen)
        return () => null
      }
    })
    const wrapper = mount(Comp, { props: { modelValue: false } })
    return { wrapper, get visible() { return visible }, get emit() { return emit } }
  }

  it('初始值取自 props', async () => {
    const { wrapper, visible } = mountDialog()
    expect(visible.value).toBe(false)
    await wrapper.setProps({ modelValue: true })
    expect(visible.value).toBe(true)
  })

  it('打开时触发 onOpen', async () => {
    const onOpen = vi.fn()
    const { wrapper } = mountDialog(onOpen)
    await wrapper.setProps({ modelValue: true })
    expect(onOpen).toHaveBeenCalledTimes(1)
    await wrapper.setProps({ modelValue: false })
    await wrapper.setProps({ modelValue: true })
    expect(onOpen).toHaveBeenCalledTimes(2)
  })

  it('本地变化 emit 给父级', async () => {
    const { wrapper, visible } = mountDialog()
    visible.value = true
    await nextTick()
    expect(wrapper.emitted('update:modelValue')).toEqual([[true]])
  })
})

describe('useResultReport', () => {
  it('openReport 设置响应式状态并可见', () => {
    const { report, openReport } = useResultReport()
    openReport({ title: 'T', summary: 'S' })
    expect(report.visible).toBe(true)
    expect(report.title).toBe('T')
    expect(report.summary).toBe('S')
    expect(report.confirmText).toBe('知道了') // BASE 默认
  })

  it('defaults 叠加且每次打开重置残留', () => {
    const { report, openReport } = useResultReport({ confirmText: '确定', tone: 'success' })
    openReport({ cancelText: '取消', confirmType: 'danger' })
    expect(report.cancelText).toBe('取消')
    expect(report.tone).toBe('success')
    openReport({ title: '再次' })
    expect(report.cancelText).toBe('') // 上一次的确认模式按钮不残留
    expect(report.title).toBe('再次')
  })

  it('confirm/cancel 关闭弹窗', () => {
    const { report, openReport, confirmReport, cancelReport } = useResultReport()
    openReport({})
    confirmReport()
    expect(report.visible).toBe(false)
    openReport({})
    cancelReport()
    expect(report.visible).toBe(false)
  })

  it('配置 cancelText 时返回 Promise 并正确 resolve', async () => {
    const { openReport, confirmReport, cancelReport } = useResultReport()
    const p1 = openReport({ cancelText: '取消' })
    confirmReport()
    await expect(p1).resolves.toBe(true)

    const p2 = openReport({ cancelText: '取消' })
    cancelReport()
    await expect(p2).resolves.toBe(false)
  })

  it('未配置 cancelText 时 openReport 返回 undefined', () => {
    const { openReport } = useResultReport()
    expect(openReport({ title: 'x' })).toBeUndefined()
  })
})

describe('useSyncLogs', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    syncAPI.getSyncLogs.mockReset()
  })
  afterEach(() => vi.useRealTimers())

  function mountLogs(options) {
    let result
    const Comp = defineComponent({
      setup() {
        result = useSyncLogs(options)
        return () => null
      }
    })
    mount(Comp)
    return result
  }

  it('refresh 整表拉取并记录 last_id', async () => {
    syncAPI.getSyncLogs.mockResolvedValue({ status: 'success', lines: [{ id: 1 }, { id: 2 }], last_id: 2, has_more: false })
    const logs = mountLogs()
    logs.taskId.value = 't1'
    await logs.refresh()
    expect(syncAPI.getSyncLogs).toHaveBeenCalledWith('t1', { after_id: 0, limit: 500 })
    expect(logs.lines.value).toHaveLength(2)
    expect(logs.lastId.value).toBe(2)
    expect(logs.error.value).toBeNull()
  })

  it('has_more 时按 last_id 翻页拉齐', async () => {
    syncAPI.getSyncLogs
      .mockResolvedValueOnce({ status: 'success', lines: [{ id: 3 }], last_id: 3, has_more: true })
      .mockResolvedValueOnce({ status: 'success', lines: [{ id: 4 }], last_id: 4, has_more: false })
    const logs = mountLogs()
    logs.taskId.value = 't1'
    await logs.refresh()
    expect(syncAPI.getSyncLogs).toHaveBeenCalledTimes(2)
    expect(syncAPI.getSyncLogs).toHaveBeenLastCalledWith('t1', { after_id: 3, limit: 500 })
    expect(logs.lines.value.map((l) => l.id)).toEqual([3, 4])
  })

  it('请求失败时记录 error 且不清空已有日志', async () => {
    syncAPI.getSyncLogs
      .mockResolvedValueOnce({ status: 'success', lines: [{ id: 1 }], last_id: 1, has_more: false })
      .mockRejectedValueOnce(new Error('boom'))
    const logs = mountLogs()
    logs.taskId.value = 't1'
    await logs.refresh()
    await logs.refresh()
    expect(logs.lines.value).toHaveLength(1)
    expect(logs.error.value).toBeInstanceOf(Error)
  })

  it('start 后按间隔轮询，任务结束后再刷新一次并停止', async () => {
    syncAPI.getSyncLogs.mockResolvedValue({ status: 'success', lines: [], last_id: 0, has_more: false })
    let done = false
    const logs = mountLogs({ interval: 1000 })
    logs.start('t1', { isDone: () => done })
    expect(syncAPI.getSyncLogs).toHaveBeenCalledTimes(1)
    expect(logs.polling.value).toBe(true)

    await vi.advanceTimersByTimeAsync(1000)
    expect(syncAPI.getSyncLogs).toHaveBeenCalledTimes(2)

    done = true
    await vi.advanceTimersByTimeAsync(1000)
    expect(syncAPI.getSyncLogs).toHaveBeenCalledTimes(3)
    expect(logs.polling.value).toBe(false)

    await vi.advanceTimersByTimeAsync(3000)
    expect(syncAPI.getSyncLogs).toHaveBeenCalledTimes(3)
    expect(logs.taskId.value).toBe('t1')
  })

  it('stop 清空日志并停止轮询', async () => {
    syncAPI.getSyncLogs.mockResolvedValue({ status: 'success', lines: [{ id: 1 }], last_id: 1, has_more: false })
    const logs = mountLogs({ interval: 1000 })
    logs.start('t1')
    await vi.advanceTimersByTimeAsync(0)
    expect(logs.lines.value).toHaveLength(1)

    logs.stop()
    expect(logs.lines.value).toHaveLength(0)
    expect(logs.taskId.value).toBeNull()
    expect(logs.polling.value).toBe(false)
    await vi.advanceTimersByTimeAsync(5000)
    expect(syncAPI.getSyncLogs).toHaveBeenCalledTimes(1)
  })
})
