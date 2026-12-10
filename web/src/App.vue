<template>
<a-config-provider :locale="zhCN" :theme="{ algorithm: theme.darkAlgorithm }">
  <Login v-if="!store.authed" />
  <a-layout v-else class="layout">
    <a-layout-sider v-model:collapsed="siderCollapsed" class="sider" :width="220" breakpoint="lg" collapsed-width="0" :trigger="null">
      <div class="brand">
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M13 2 3 14h7l-1 8 10-12h-7l1-8z"/></svg>
        <span>PengAPI</span>
      </div>
      <a-menu theme="dark" mode="inline" :selected-keys="[store.tab]" @click="onMenu">
        <a-menu-item v-for="t in tabs" :key="t.key">{{ t.label }}</a-menu-item>
        <a-menu-item key="__logout" class="logout-item">退出</a-menu-item>
      </a-menu>
    </a-layout-sider>
    <a-layout>
      <a-layout-header class="topbar">
        <button class="sider-toggle" aria-label="菜单" @click="siderCollapsed = !siderCollapsed">
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><path d="M4 6h16M4 12h16M4 18h16"/></svg>
        </button>
        <h2>{{ tabLabel }}</h2>
      </a-layout-header>
      <a-layout-content class="content">
        <Channels v-if="store.tab === 'channels'" />
        <Models v-else-if="store.tab === 'models'" />
        <Mappings v-else-if="store.tab === 'mappings'" />
        <Tokens v-else-if="store.tab === 'tokens'" />
        <Logs v-else-if="store.tab === 'logs'" />
      </a-layout-content>
    </a-layout>
  </a-layout>
</a-config-provider>
</template>

<script setup>
import { computed, defineAsyncComponent, onMounted, ref } from 'vue'
import zhCN from 'ant-design-vue/es/locale/zh_CN'
import { message, theme } from 'ant-design-vue'
import { api } from './api'
import { guard, loadInitial, refreshTab, store, tabs } from './store'
// 页面组件按需加载：每个页面单独成 chunk，首屏只下载当前页代码
// 注意必须用 defineAsyncComponent 包裹，裸的 () => import() 会被当成函数组件渲染出 [object Promise]
const Login = defineAsyncComponent(() => import('./views/Login.vue'))
const Channels = defineAsyncComponent(() => import('./views/Channels.vue'))
const Models = defineAsyncComponent(() => import('./views/Models.vue'))
const Mappings = defineAsyncComponent(() => import('./views/Mappings.vue'))
const Tokens = defineAsyncComponent(() => import('./views/Tokens.vue'))
const Logs = defineAsyncComponent(() => import('./views/Logs.vue'))

const siderCollapsed = ref(false)

// 窄屏（低于 sider 的 lg 断点）下切换侧边栏，展开态下点菜单项自动收起
const isNarrow = () => window.matchMedia('(max-width: 991.5px)').matches

const tabLabel = computed(() => (tabs.find(t => t.key === store.tab) || {}).label || '')

function onMenu({ key }) {
  if (key === '__logout') { logout(); return }
  store.tab = key
  // 进页面就重拉该页依赖的数据：别的页面可能刚改过（如渠道优先级影响映射的尝试顺序），
  // 靠首屏缓存会显示旧数据。不 await，页面先切过去，数据回来自动重渲染。
  refreshTab(key)
  if (isNarrow()) siderCollapsed.value = true
}

async function logout() {
  await guard(async () => { await api('/logout', { method: 'POST' }) })
  store.authed = false
}

onMounted(async () => {
  try {
    await api('/me')
    store.authed = true
    const ready = await guard(loadInitial)
    if (!ready) message.warning('部分数据未加载成功，切换页面会自动重试')
  } catch (e) { /* 未登录，停在登录页 */ }
})
</script>
