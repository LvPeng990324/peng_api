<template>
  <a-modal v-model:open="visible" :title="'绑定模型：' + state.name" :width="MODAL_WIDTH.lg" :footer="null">
    <p class="dim" style="margin: 0 0 10px">
      从上到下的顺序就是请求进来后的尝试顺序，拖动任意行调整，松手即保存；编号只给会参与调用的模型，渠道已禁用或处于临时禁用期的模型不参与调用、不占编号，但同样可以拖动调整位置。
    </p>
    <a-table
      :scroll="{ x: 'max-content' }"
      :data-source="state.models"
      :columns="columns"
      row-key="id"
      :pagination="false"
      size="small"
      :row-class-name="rowClass"
      :custom-row="customRow"
    >
      <template #bodyCell="{ column, record: m }">
        <template v-if="column.key === 'order'">
          <span v-if="m.order" class="order-num">{{ m.order }}</span>
          <span v-else class="dim">-</span>
        </template>
        <template v-else-if="column.key === 'name'">
          <span class="mono" :class="{ dim: !m.channel_enabled }">{{ m.name }}</span>
        </template>
        <template v-else-if="column.key === 'channel'">
          {{ m.channel_name }}
          <span v-if="!m.channel_enabled" class="err" style="margin-left: 6px; font-size: 12px">渠道已禁用</span>
        </template>
        <template v-else-if="column.key === 'state'">
          <span v-if="m.temp_disabled" class="err" style="font-size: 12px">
            临时禁用至 {{ fmtTime(m.disabled_until * 1000) }}
          </span>
          <span v-else class="dim">-</span>
        </template>
      </template>
    </a-table>
  </a-modal>
</template>

<script setup>
import { reactive, ref } from 'vue'
import { api } from '../api'
import { guard, loadMappings } from '../store'
import { fmtTime, MODAL_WIDTH, tempDisabled } from '../utils'

const visible = ref(false)
const state = reactive({ id: null, name: '', models: [] })
const dragFrom = ref(-1)
const dragOver = ref(-1)

const columns = [
  { title: '调用顺序', key: 'order', width: 90 },
  { title: 'ID', dataIndex: 'id', width: 60 },
  { title: '模型', key: 'name' },
  { title: '所属渠道', key: 'channel' },
  { title: '状态', key: 'state', width: 200 },
]

// 编号只给真正参与调用的项（启用渠道 + 未临时禁用），其余显示「-」
function decorate(list) {
  let rank = 0
  return list.map(b => ({
    ...b,
    order: b.channel_enabled && !b.temp_disabled ? ++rank : null,
  }))
}

function rowClass(record, index) {
  const classes = []
  if (record.temp_disabled) classes.push('b-row-temp')
  if (index === dragFrom.value) classes.push('b-row-dragging')
  if (dragFrom.value !== -1 && index === dragOver.value && index !== dragFrom.value) classes.push('b-row-over')
  return classes.join(' ')
}

// 原生 HTML5 拖拽：整行可拖，拖到目标行位置即插入到该处
const customRow = (record, index) => ({
  draggable: true,
  onDragstart: (e) => {
    dragFrom.value = index
    if (e.dataTransfer) {
      e.dataTransfer.effectAllowed = 'move'
      e.dataTransfer.setData('text/plain', String(record.id))
    }
  },
  onDragover: (e) => {
    if (dragFrom.value === -1) return
    e.preventDefault()
    if (e.dataTransfer) e.dataTransfer.dropEffect = 'move'
    dragOver.value = index
  },
  onDrop: (e) => {
    e.preventDefault()
    if (dragFrom.value !== -1) moveRow(dragFrom.value, index)
    resetDrag()
  },
  onDragend: resetDrag,
})

function resetDrag() {
  dragFrom.value = -1
  dragOver.value = -1
}

async function moveRow(from, to) {
  if (from === to) return
  const prev = state.models
  const next = [...prev]
  const [item] = next.splice(from, 1)
  next.splice(to, 0, item)
  state.models = decorate(next)
  const ids = state.models.map(x => x.id)
  const ok = await guard(async () => {
    await api('/mappings/' + state.id + '/models/order', { method: 'PUT', body: { model_ids: ids } })
    await loadMappings()
    return true
  })
  // 保存失败：回滚到拖拽前的顺序
  if (!ok) state.models = decorate(prev)
}

function show(m) {
  state.id = m.id
  state.name = m.name
  resetDrag()
  // 后端已按该映射自己的 sort_order 排好（sort_order ASC, 模型 id ASC）
  state.models = decorate((m.bound_models || []).map(b => ({
    ...b,
    channel_enabled: b.channel_enabled !== false,
    temp_disabled: tempDisabled(b),
  })))
  visible.value = true
}

defineExpose({ show })
</script>

<style scoped>
/* 临时禁用中的绑定模型：整行红字，不参与调用也不占调用顺序编号 */
:deep(.b-row-temp) > td {
  color: #f87171;
}
:deep(tr[draggable='true']) {
  cursor: grab;
}
:deep(.b-row-dragging) > td {
  opacity: 0.45;
}
:deep(.b-row-over) > td {
  box-shadow: inset 0 2px 0 #1677ff;
}
</style>
