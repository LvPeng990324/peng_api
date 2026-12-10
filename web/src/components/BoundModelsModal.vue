<template>
  <a-modal v-model:open="visible" :title="'绑定模型：' + state.name" :width="MODAL_WIDTH.lg" :footer="null">
    <p class="dim" style="margin: 0 0 10px">
      顺序 = 请求进来后实际尝试顺序：渠道优先级高者优先，同渠道按模型 ID 升序；渠道已禁用或处于临时禁用期的模型不参与调用，排在末尾。
    </p>
    <a-table
      :scroll="{ x: 'max-content' }"
      :data-source="state.models"
      :columns="columns"
      row-key="id"
      :pagination="false"
      size="small"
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
import { fmtTime, MODAL_WIDTH, tempDisabled } from '../utils'

const visible = ref(false)
const state = reactive({ name: '', models: [] })
const columns = [
  { title: '调用顺序', key: 'order', width: 90 },
  { title: 'ID', dataIndex: 'id', width: 60 },
  { title: '模型', key: 'name' },
  { title: '所属渠道', key: 'channel' },
  { title: '渠道优先级', dataIndex: 'channel_priority', width: 100 },
  { title: '状态', key: 'state', width: 200 },
]

// 临时禁用的行整行红字，位置由后端排序保证排在末尾
const customRow = (record) => ({ class: tempDisabled(record) ? 'b-row-temp' : '' })

function show(m) {
  state.name = m.name
  // 后端已按 c.enabled DESC、(临时禁用) ASC、c.priority DESC、m.id ASC 排好；这里只给真正参与调用的项编号
  let rank = 0
  state.models = (m.bound_models || []).map(b => {
    const enabled = b.channel_enabled !== false
    const temp = tempDisabled(b)
    return { ...b, channel_enabled: enabled, temp_disabled: temp, order: enabled && !temp ? ++rank : null }
  })
  visible.value = true
}

defineExpose({ show })
</script>

<style scoped>
/* 临时禁用中的绑定模型：整行红字，不参与调用也不占调用顺序编号 */
:deep(.b-row-temp) > td {
  color: #f87171;
}
</style>
