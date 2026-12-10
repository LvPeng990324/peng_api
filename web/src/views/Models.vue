<template>
<div class="page-card">
  <div class="page-bar">
    <span class="dim">渠道下的模型实体（上游真实模型名）</span>
    <a-button type="primary" @click="openModelForm(null)">新建模型</a-button>
  </div>

  <a-table
    :scroll="{ x: 'max-content' }"
    :data-source="store.models"
    :columns="columns"
    row-key="id"
    :pagination="false"
    :custom-row="customRow"
  >
    <template #bodyCell="{ column, record: m }">
      <template v-if="column.key === 'name'"><span class="mono">{{ m.name }}</span></template>
      <template v-else-if="column.key === 'mappings'">
        <span class="mono wrap">{{ (m.mappings || []).join(', ') || '-' }}</span>
      </template>
      <template v-else-if="column.key === 'disabled_until'">
        <span v-if="tempDisabled(m)">{{ fmtTime(m.disabled_until * 1000) }}</span>
        <span v-else class="dim">-</span>
      </template>
      <template v-else-if="column.key === 'created_at'">{{ fmtTime(m.created_at) }}</template>
      <template v-else-if="column.key === 'ops'">
        <a-space>
          <a @click="openModelForm(m)">编辑</a>
          <a class="err" @click="delModel(m)">删除</a>
        </a-space>
      </template>
    </template>
  </a-table>

  <a-modal v-model:open="modelFormOpen" :title="modelForm.id ? '编辑模型' : '新建模型'" :width="MODAL_WIDTH.md" :confirm-loading="modelSaving" @ok="saveModel">
    <a-form layout="vertical">
      <a-form-item label="所属渠道">
        <a-select v-model:value="modelForm.channel_id" :disabled="!!modelForm.id">
          <a-select-option v-for="c in store.channels" :key="c.id" :value="c.id">{{ c.name }}</a-select-option>
        </a-select>
      </a-form-item>
      <a-form-item label="名称">
        <a-input v-model:value="modelForm.name" placeholder="上游模型名，如 glm-5.3" />
      </a-form-item>
      <a-form-item v-if="modelForm.id" label="临时禁用时长">
        <a-space>
          <a-input-number v-model:value="modelForm.disable_value" :min="0" :precision="0" style="width: 160px" />
          <a-select v-model:value="modelForm.disable_unit" style="width: 96px" :options="disableUnits" />
        </a-space>
        <p class="dim" style="margin-top: 4px">{{ disableHint }}</p>
      </a-form-item>
      <a-form-item v-if="modelForm.id" label="绑定标准名">
        <a-select
          v-model:value="modelForm.mapping_ids"
          mode="multiple"
          allow-clear
          placeholder="选择要绑定的标准名，可多选"
          :options="mappingOptions"
          option-filter-prop="label"
        />
        <p class="dim" style="margin-top: 4px">
          保存时整体替换该模型与标准名的绑定关系，与在「模型映射」页编辑绑定模型等价；清空即解除全部绑定。
        </p>
      </a-form-item>
      <div v-else class="dim" style="margin-bottom: 12px">创建后点「编辑」可绑定到标准名、设置临时禁用。</div>
    </a-form>
  </a-modal>
</div>
</template>

<script setup>
import { computed, onMounted, reactive, ref } from 'vue'
import { Modal } from 'ant-design-vue'
import { api } from '../api'
import { ensureLoaded, guard, loadMappings, loadModels, store } from '../store'
import { fmtTime, MODAL_WIDTH, tempDisabled } from '../utils'

const columns = [
  { title: 'ID', dataIndex: 'id', width: 60 },
  { title: '名称', key: 'name' },
  { title: '所属渠道', dataIndex: 'channel_name', customRender: ({ text }) => text || '-' },
  { title: '绑定标准名', key: 'mappings' },
  { title: '临时禁用至', key: 'disabled_until', width: 180, className: 'col-temp' },
  { title: '创建时间', key: 'created_at', width: 170 },
  { title: '操作', key: 'ops', width: 120 },
]

// 临时禁用（失败自动禁用或手动设置，期内不可命中）→ 红字中横线；
// 所属渠道禁用 → 灰字中横线。两者都命中时按临时禁用展示，因为它才是「为什么现在调不通」的直接原因。
function rowClass(m) {
  if (tempDisabled(m)) return 'model-row-temp'
  return m.channel_enabled === false ? 'model-row-off' : ''
}
const customRow = (record) => ({ class: rowClass(record) })

const disableUnits = [
  { value: 60, label: '分钟' },
  { value: 3600, label: '小时' },
  { value: 86400, label: '天' },
]

const modelFormOpen = ref(false)
const modelForm = reactive({
  id: null, channel_id: null, name: '', mapping_ids: [],
  disabled_until: 0, disable_value: 0, disable_unit: 60,
})
const modelSaving = ref(false)

const mappingOptions = computed(() => store.mappings.map(x => ({ label: x.name, value: x.id })))

// 当前状态写清楚，避免「打开编辑页什么都没改一保存就把禁用解除了」这种静默行为
const disableHint = computed(() => {
  const cur = tempDisabled(modelForm)
    ? `当前临时禁用至 ${fmtTime(modelForm.disabled_until * 1000)}`
    : '当前未临时禁用'
  return `${cur}。填时长表示从现在起禁用这么久，填 0 保存即解除；请求失败（5xx/429/超时）也会自动禁用一段时间。`
})

function openModelForm(m) {
  if (m) {
    Object.assign(modelForm, {
      id: m.id, channel_id: m.channel_id, name: m.name, mapping_ids: m.mapping_ids || [],
      disabled_until: m.disabled_until || 0, disable_value: 0, disable_unit: 60,
    })
  } else {
    Object.assign(modelForm, {
      id: null, channel_id: store.channels.length ? store.channels[0].id : null, name: '', mapping_ids: [],
      disabled_until: 0, disable_value: 0, disable_unit: 60,
    })
  }
  modelFormOpen.value = true
}

async function saveModel() {
  modelSaving.value = true
  try {
    await guard(async () => {
      if (modelForm.id) {
        await api('/models/' + modelForm.id, {
          method: 'PUT',
          body: {
            name: modelForm.name,
            mapping_ids: modelForm.mapping_ids,
            // 后端按秒换算成绝对时间戳，避免本机时钟偏差
            disable_seconds: Math.max(0, Math.round(modelForm.disable_value || 0)) * modelForm.disable_unit,
          },
        })
      } else {
        await api('/models', { method: 'POST', body: { channel_id: modelForm.channel_id, name: modelForm.name } })
      }
      modelFormOpen.value = false
      // 绑定是双向的：模型页与映射页的数据都要刷新
      await Promise.all([loadModels(), loadMappings()])
    })
  } finally {
    modelSaving.value = false
  }
}

function delModel(m) {
  Modal.confirm({
    title: `删除模型「${m.name}」？与标准名的绑定关系会一并移除。`,
    okText: '删除',
    okButtonProps: { danger: true },
    onOk: () => guard(async () => {
      await api('/models/' + m.id, { method: 'DELETE' })
      await Promise.all([loadModels(), loadMappings()])
    }),
  })
}

onMounted(() => Promise.all([ensureLoaded('models'), ensureLoaded('mappings')]))
</script>

<style scoped>
/* 渠道已禁用的模型：整行文字加删除线并压暗，最后一列「操作」保持正常可点 */
:deep(.model-row-off) > td {
  text-decoration: line-through;
  color: #94a3b8;
}
:deep(.model-row-off) > td:last-child {
  text-decoration: none;
  color: inherit;
}
/* 临时禁用中：整行红字 + 中横线；「临时禁用至」列与「操作」列不划线，保留可读的时间与按钮 */
:deep(.model-row-temp) > td {
  text-decoration: line-through;
  color: #f87171;
}
:deep(.model-row-temp) > td.col-temp,
:deep(.model-row-temp) > td:last-child {
  text-decoration: none;
}
:deep(.model-row-temp) > td:last-child {
  color: inherit;
}
</style>
