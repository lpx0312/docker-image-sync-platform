import { describe, it, expect } from 'vitest'
import {
  getSyncStatusType,
  getSyncStatusText,
  getGitHubStatusType,
  getGitHubStatusText,
  getGitHubConclusionType,
  getGitHubConclusionText,
  getSyncEngineText,
  getSyncModeText,
  getSyncArchHint,
  getStatusType,
  getStatusText,
  syncModeOptions,
  syncArchOptions
} from '@/utils/status'

describe('同步状态映射', () => {
  it.each([
    ['pending', 'info'],
    ['syncing', 'warning'],
    ['success', 'success'],
    ['failed', 'danger']
  ])('%s -> 类型 %s', (status, type) => {
    expect(getSyncStatusType(status)).toBe(type)
  })

  it.each([
    ['pending', '等待中'],
    ['syncing', '同步中'],
    ['success', '成功'],
    ['failed', '失败']
  ])('%s -> 文本 %s', (status, text) => {
    expect(getSyncStatusText(status)).toBe(text)
  })

  it('未知状态兜底', () => {
    expect(getSyncStatusType('whatever')).toBe('info')
    expect(getSyncStatusText('whatever')).toBe('未知')
    expect(getSyncStatusType(undefined)).toBe('info')
    expect(getSyncStatusText(null)).toBe('未知')
  })
})

describe('GitHub 状态映射', () => {
  it.each([
    ['pending', 'info'],
    ['queued', 'info'],
    ['in_progress', 'warning'],
    ['completed', 'success']
  ])('%s -> 类型 %s', (status, type) => {
    expect(getGitHubStatusType(status)).toBe(type)
  })

  it.each([
    ['pending', '等待中'],
    ['queued', '排队中'],
    ['in_progress', '执行中'],
    ['completed', '已完成']
  ])('%s -> 文本 %s', (status, text) => {
    expect(getGitHubStatusText(status)).toBe(text)
  })

  it('未知状态兜底', () => {
    expect(getGitHubStatusType('xxx')).toBe('info')
    expect(getGitHubStatusText('xxx')).toBe('未知')
  })
})

describe('GitHub 结论映射', () => {
  it.each([
    ['success', 'success', '成功'],
    ['failure', 'danger', '失败'],
    ['cancelled', 'warning', '已取消'],
    ['skipped', 'info', '已跳过'],
    ['timed_out', 'danger', '超时']
  ])('%s -> %s/%s', (conclusion, type, text) => {
    expect(getGitHubConclusionType(conclusion)).toBe(type)
    expect(getGitHubConclusionText(conclusion)).toBe(text)
  })

  it('未知结论兜底', () => {
    expect(getGitHubConclusionType('zzz')).toBe('info')
    expect(getGitHubConclusionText('zzz')).toBe('未知')
  })
})

describe('统一入口 getStatusType/getStatusText', () => {
  it('默认按 sync 类型分发', () => {
    expect(getStatusType('failed')).toBe('danger')
    expect(getStatusText('failed')).toBe('失败')
  })

  it('github-status 分发', () => {
    expect(getStatusType('in_progress', 'github-status')).toBe('warning')
    expect(getStatusText('in_progress', 'github-status')).toBe('执行中')
  })

  it('github-conclusion 分发', () => {
    expect(getStatusType('timed_out', 'github-conclusion')).toBe('danger')
    expect(getStatusText('timed_out', 'github-conclusion')).toBe('超时')
  })

  it('未知分发类型兜底', () => {
    expect(getStatusType('failed', 'bogus')).toBe('info')
    expect(getStatusText('failed', 'bogus')).toBe('未知')
  })
})

describe('同步方式与同步类型映射', () => {
  it('同步方式文本，缺省按 GitHub Actions 处理', () => {
    expect(getSyncEngineText('github_actions')).toBe('GitHub Actions')
    expect(getSyncEngineText('images_repo_sync')).toBe('接口同步')
    expect(getSyncEngineText('')).toBe('GitHub Actions')
    expect(getSyncEngineText(undefined)).toBe('GitHub Actions')
  })

  it('同步类型文本与选项值和后端常量一致', () => {
    expect(getSyncModeText('flat')).toBe('单一项目（扁平）')
    expect(getSyncModeText('preserve_path')).toBe('保持源项目路径')
    expect(getSyncModeText('replace_host')).toBe('仅替换仓库地址')
    expect(getSyncModeText('unknown')).toBe('—')
    expect(syncModeOptions.map((opt) => opt.value)).toEqual(['flat', 'preserve_path', 'replace_host'])
    expect(syncArchOptions.map((opt) => opt.value)).toEqual(['amd64arm64', 'all', 'amd64', 'arm64'])
    expect(getSyncArchHint('amd64arm64')).toContain('linux/amd64')
    expect(getSyncArchHint('unknown')).toBe('')
  })

  it('重试中与已跳过状态有对应文案', () => {
    expect(getSyncStatusText('retrying')).toBe('重试中')
    expect(getSyncStatusText('skipped')).toBe('已跳过')
  })
})
