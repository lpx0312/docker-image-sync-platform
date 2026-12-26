/**
 * 状态映射工具函数
 *
 * 提供镜像同步状态、GitHub Actions 状态的映射和格式化功能
 */

/**
 * 镜像同步状态类型映射
 */
const syncStatusTypeMap = {
  pending: 'info',
  syncing: 'warning',
  success: 'success',
  failed: 'danger',
  retrying: 'warning',
  skipped: 'info'
}

/**
 * 镜像同步状态文本映射
 */
const syncStatusTextMap = {
  pending: '等待中',
  syncing: '同步中',
  success: '成功',
  failed: '失败',
  retrying: '重试中',
  skipped: '已跳过'
}

/**
 * 同步方式（引擎）文本映射
 */
const syncEngineTextMap = {
  github_actions: 'GitHub Actions',
  images_repo_sync: '接口同步'
}

/**
 * 接口同步的目标路径模式（与后端 SyncMode* 常量一致）
 */
export const syncModeOptions = [
  { value: 'flat', label: '单一项目（扁平）', hint: '所有镜像放进默认项目，只保留镜像名：lpx03/nginx:1.25' },
  { value: 'preserve_path', label: '保持源项目路径', hint: '放进默认项目并保留源路径：lpx03/bitnami/redis:7.0' },
  { value: 'replace_host', label: '仅替换仓库地址', hint: '不加默认项目，仅把仓库地址换掉：bitnami/redis:7.0' }
]

/**
 * 接口同步的架构选项（与后端 SyncArch* 常量一致）
 */
export const syncArchOptions = [
  { value: 'amd64arm64', label: 'AMD64 + ARM64' },
  { value: 'all', label: '全部架构' },
  { value: 'amd64', label: '仅 AMD64' },
  { value: 'arm64', label: '仅 ARM64' }
]

/**
 * 架构取值的中文说明
 */
const syncArchHintMap = {
  amd64arm64: '仅保留 linux/amd64 与 linux/arm64，体积更小',
  all: '完整 manifest list 原样复制，含 386 / arm v7 / ppc64le / s390x 等',
  amd64: '仅保留 linux/amd64',
  arm64: '仅保留 linux/arm64'
}

/**
 * 获取接口同步架构取值的说明
 *
 * @param {string} arch - 架构取值
 * @returns {string} 说明文案
 */
export function getSyncArchHint(arch) {
  return syncArchHintMap[arch] || ''
}

const syncModeTextMap = Object.fromEntries(syncModeOptions.map((opt) => [opt.value, opt.label]))

/**
 * GitHub Actions 状态类型映射
 */
const githubStatusTypeMap = {
  pending: 'info',
  queued: 'info',
  in_progress: 'warning',
  completed: 'success'
}

/**
 * GitHub Actions 状态文本映射
 */
const githubStatusTextMap = {
  pending: '等待中',
  queued: '排队中',
  in_progress: '执行中',
  completed: '已完成'
}

/**
 * GitHub Actions 结论类型映射
 */
const githubConclusionTypeMap = {
  success: 'success',
  failure: 'danger',
  cancelled: 'warning',
  skipped: 'info',
  timed_out: 'danger'
}

/**
 * GitHub Actions 结论文本映射
 */
const githubConclusionTextMap = {
  success: '成功',
  failure: '失败',
  cancelled: '已取消',
  skipped: '已跳过',
  timed_out: '超时'
}

/**
 * 获取镜像同步状态的 Element Plus Tag 类型
 *
 * @param {string} status - 同步状态
 * @returns {string} Tag 类型
 */
export function getSyncStatusType(status) {
  return syncStatusTypeMap[status] || 'info'
}

/**
 * 获取镜像同步状态的中文文本
 *
 * @param {string} status - 同步状态
 * @returns {string} 状态文本
 */
export function getSyncStatusText(status) {
  return syncStatusTextMap[status] || '未知'
}

/**
 * 获取 GitHub Actions 状态的 Element Plus Tag 类型
 *
 * @param {string} status - GitHub Actions 状态
 * @returns {string} Tag 类型
 */
export function getGitHubStatusType(status) {
  return githubStatusTypeMap[status] || 'info'
}

/**
 * 获取 GitHub Actions 状态的中文文本
 *
 * @param {string} status - GitHub Actions 状态
 * @returns {string} 状态文本
 */
export function getGitHubStatusText(status) {
  return githubStatusTextMap[status] || '未知'
}

/**
 * 获取 GitHub Actions 结论的 Element Plus Tag 类型
 *
 * @param {string} conclusion - GitHub Actions 结论
 * @returns {string} Tag 类型
 */
export function getGitHubConclusionType(conclusion) {
  return githubConclusionTypeMap[conclusion] || 'info'
}

/**
 * 获取 GitHub Actions 结论的中文文本
 *
 * @param {string} conclusion - GitHub Actions 结论
 * @returns {string} 结论文本
 */
export function getGitHubConclusionText(conclusion) {
  return githubConclusionTextMap[conclusion] || '未知'
}

/**
 * 获取同步方式的中文文本（旧记录没有 engine 字段时按 GitHub Actions 处理）
 *
 * @param {string} engine - 同步方式
 * @returns {string} 方式文本
 */
export function getSyncEngineText(engine) {
  return syncEngineTextMap[engine || 'github_actions'] || engine
}

/**
 * 获取接口同步目标路径模式的中文文本
 *
 * @param {string} mode - 同步类型
 * @returns {string} 类型文本
 */
export function getSyncModeText(mode) {
  return syncModeTextMap[mode] || '—'
}

/**
 * 统一的状态类型获取函数（自动判断状态类型）
 *
 * @param {string} status - 状态值
 * @param {string} type - 状态类型 'sync' | 'github-status' | 'github-conclusion'
 * @returns {string} Tag 类型
 */
export function getStatusType(status, type = 'sync') {
  switch (type) {
    case 'sync':
      return getSyncStatusType(status)
    case 'github-status':
      return getGitHubStatusType(status)
    case 'github-conclusion':
      return getGitHubConclusionType(status)
    default:
      return 'info'
  }
}

/**
 * 统一的状态文本获取函数（自动判断状态类型）
 *
 * @param {string} status - 状态值
 * @param {string} type - 状态类型 'sync' | 'github-status' | 'github-conclusion'
 * @returns {string} 状态文本
 */
export function getStatusText(status, type = 'sync') {
  switch (type) {
    case 'sync':
      return getSyncStatusText(status)
    case 'github-status':
      return getGitHubStatusText(status)
    case 'github-conclusion':
      return getGitHubConclusionText(status)
    default:
      return '未知'
  }
}

export default {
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
  getStatusText
}
