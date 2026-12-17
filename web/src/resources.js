import { reactive } from 'vue'
import { message } from 'ant-design-vue'
import { api } from './api'
import { loaded, store } from './state'

// 错误反馈与登录态切换是 UI 职责，和加载逻辑分开。
function reportError(e) {
  if (e.status === 401) {
    store.authed = false
    return
  }
  message.error(e.message)
}

// guard 捕获异常做反馈，并把 fn 的结果原样返回，调用方可以感知失败。
export async function guard(fn) {
  try {
    return await fn()
  } catch (e) {
    reportError(e)
    return false
  }
}

const loaders = {
  channels: async () => { store.channels = (await api('/channels')).data || [] },
  models: async () => { store.models = (await api('/models')).data || [] },
  mappings: async () => { store.mappings = (await api('/mappings')).data || [] },
  tokens: async () => { store.tokens = (await api('/tokens')).data || [] },
}

const pending = {}

async function load(name) {
  await guard(async () => {
    await loaders[name]()
    loaded[name] = true
  })
}

// 同一资源的并发请求合并成一个：先到的那次结果对后到者同样是新数据。
function fetchResource(name) {
  if (!pending[name]) {
    pending[name] = load(name).finally(() => { delete pending[name] })
  }
  return pending[name]
}

// ensureLoaded 幂等：已加载过就不再请求，用于页面挂载时补齐首屏数据。
export async function ensureLoaded(name) {
  if (loaded[name]) return
  return fetchResource(name)
}

// reload 忽略 loaded 标记强制重拉，用于切页刷新（别的页面可能刚改过数据）。
async function reload(name) {
  return fetchResource(name)
}

// 每个页面依赖的服务端数据：切到该页时全部重拉，避免显示进页面前缓存的旧数据。
// 日志页的日志本身自己在 onMounted 里按筛选条件分页拉取，这里只补筛选下拉用的渠道/token。
const tabDeps = {
  channels: ['channels', 'models'],
  models: ['models', 'mappings', 'channels'],
  mappings: ['mappings', 'models'],
  tokens: ['tokens', 'mappings'],
  logs: ['channels', 'tokens'],
}

// refreshTab：进入页面时刷新该页依赖的数据。额度是渠道页的展示项且要打上游接口，
// 只在真正进入渠道页时才查，切到别的页不白花次数。
export async function refreshTab(tab) {
  await Promise.all((tabDeps[tab] || []).map(reload))
  if (tab === 'channels') await loadChannelQuotas()
}

export async function loadChannels() { await load('channels'); await loadChannelQuotas() }
export async function loadModels() { await load('models') }
export async function loadMappings() { await load('mappings') }
export async function loadTokens() { await load('tokens') }

export async function loadQuotaTypes() {
  await guard(async () => { store.quotaTypes = (await api('/quota-types')).data || [] })
}

export async function loadInitial() {
  await Promise.all([
    ensureLoaded('channels'), ensureLoaded('models'),
    ensureLoaded('mappings'), ensureLoaded('tokens'), loadQuotaTypes(),
  ])
  // 首屏落在渠道页，额度一并查（之后由切页的 refreshTab 负责重查）
  await loadChannelQuotas()
  // guard 会吞掉异常，用 loaded 标记让 App 知道是否全部就绪。
  return Object.values(loaded).every(Boolean)
}

async function loadChannelQuotas() {
  const channels = store.channels.filter(c => c.quota_type)
  await Promise.all(channels.map(async c => {
    // 复用已有状态对象并保留上一次的额度，重刷时单元格不会闪回「加载中…」
    let state = store.quotaState[c.id]
    if (!state) {
      state = reactive({ quota: null, error: '', loading: true })
      store.quotaState[c.id] = state
    }
    state.loading = true
    state.error = ''
    try {
      state.quota = (await api('/channels/' + c.id + '/quota')).data || null
    } catch (e) {
      state.error = e.message
    } finally {
      state.loading = false
    }
  }))
}

// 手动刷新所有渠道额度：重新请求每个渠道的额度接口，更新界面显示。
export async function refreshChannelQuotas() {
  await loadChannelQuotas()
}
