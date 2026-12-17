<template>
  <a-modal v-model:open="open" title="编辑 Token" :width="MODAL_WIDTH.sm" :confirm-loading="saving" @ok="save">
    <a-form layout="vertical">
      <a-form-item label="名称">
        <a-input v-model:value="form.name" placeholder="如 cline" @keyup.enter="save" />
      </a-form-item>
      <a-form-item label="启用">
        <a-switch v-model:checked="form.enabled" checked-children="启用" un-checked-children="禁用" />
      </a-form-item>
      <a-form-item
        label="强制映射模式"
        extra="开启后，该 Token 的请求不论携带什么 model，都强制路由到所选标准名；留空即不开启"
      >
        <a-select
          v-model:value="form.force_mapping_id"
          :options="mappingOptions"
          allow-clear
          placeholder="未开启（按请求的 model 正常匹配）"
          style="width: 100%"
        />
      </a-form-item>
    </a-form>
  </a-modal>
</template>

<script setup>
import { computed, reactive, ref } from 'vue'
import { message } from 'ant-design-vue'
import { api } from '../api'
import { guard, store } from '../store'
import { MODAL_WIDTH } from '../utils'

const emit = defineEmits(['saved'])
const open = ref(false)
const saving = ref(false)

const form = reactive({ id: null, name: '', enabled: true, force_mapping_id: null })
const mappingOptions = computed(() => store.mappings.map((m) => ({ value: m.id, label: m.name })))

function show(t) {
  Object.assign(form, {
    id: t.id,
    name: t.name,
    enabled: t.enabled,
    force_mapping_id: t.force_mapping_id || null,
  })
  open.value = true
}

async function save() {
  if (!form.name.trim()) {
    message.warning('名称不能为空')
    return
  }
  saving.value = true
  try {
    await guard(async () => {
      await api('/tokens/' + form.id, {
        method: 'PUT',
        body: {
          name: form.name.trim(),
          enabled: form.enabled,
          force_mapping_id: form.force_mapping_id || 0,
        },
      })
      open.value = false
      emit('saved')
    })
  } finally {
    saving.value = false
  }
}

defineExpose({ show })
</script>
