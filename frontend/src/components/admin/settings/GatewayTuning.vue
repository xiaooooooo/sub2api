<template>
  <section class="card" :aria-label="label('title')">
    <div class="space-y-1 px-6 py-4">
      <h2 class="text-lg font-semibold text-gray-900 dark:text-white">{{ label('title') }}</h2>
      <p class="text-sm text-gray-500 dark:text-gray-400">{{ label('intro') }}</p>
    </div>
    <div v-if="failure" class="px-6 pb-4 text-sm text-red-600" role="alert">
      {{ failure }}
      <button type="button" class="btn btn-secondary" @click="load">{{ label('retry') }}</button>
    </div>
    <fieldset v-if="draft" :disabled="busy" class="min-w-0">
      <details v-for="group in groups" :key="group.name" :open="group.name === 'queue'"
        class="border-t border-gray-100 dark:border-dark-700">
        <summary class="cursor-pointer px-6 py-4 font-medium text-gray-800 dark:text-gray-100">{{ label(group.name) }}</summary>
        <div class="space-y-5 px-6 pb-6">
          <template v-if="group.name === 'cache'">
            <div class="flex flex-wrap items-center gap-3">
              <button type="button" class="btn btn-secondary btn-sm" :disabled="reading" @click="loadHosts">{{ label('import') }}</button>
              <router-link to="/admin/accounts" class="text-sm text-primary-600 hover:underline">{{ label('link') }} →</router-link>
            </div>
            <p class="text-xs text-gray-500 dark:text-gray-400">{{ label('note') }}</p>
          </template>
          <div v-for="field in group.fields" :key="field.key"
            class="flex gap-4" :class="field.kind === 'list' ? 'flex-col' : 'items-center justify-between'">
            <div>
              <label :for="field.key" class="text-sm font-medium text-gray-800 dark:text-gray-200">{{ label(field.key) }}</label>
              <p :id="field.key + '-hint'" class="mt-1 max-w-2xl text-xs leading-5 text-gray-500 dark:text-gray-400">
                {{ label(field.key + '_hint') }} {{ field.kind === 'list' ? label('rules') : '' }}
              </p>
            </div>
            <Toggle v-if="field.kind === 'toggle'" :id="field.key" v-model="draft[field.key]"
              :aria-label="label(field.key)" :aria-describedby="field.key + '-hint'" />
            <input v-else-if="field.kind === 'number'" :id="field.key" v-model.number="draft[field.key]"
              type="number" class="input w-28 shrink-0" required :min="field.min" :max="field.max"
              :step="field.key === 'error_percent' ? 'any' : 1" :aria-describedby="field.key + '-hint'" />
            <select v-else-if="field.kind === 'mode'" :id="field.key" v-model="draft[field.key]" class="input w-auto shrink-0">
              <option v-for="mode in ['auto', 'list', 'off']" :key="mode" :value="mode">{{ label(mode) }}</option>
            </select>
            <div v-else class="space-y-2">
              <select v-if="hosts.length" :aria-label="label('choose')" class="input" @change="insertHost(field.key, $event)">
                <option value="">{{ label('choose') }}</option>
                <option v-for="host in hosts" :key="host" :value="host">{{ host }}</option>
              </select>
              <textarea :id="field.key" v-model="rules[field.key]" class="input font-mono text-sm" rows="3" spellcheck="false"
                :placeholder="examples[field.key]" :aria-describedby="field.key + '-hint'" />
            </div>
          </div>
        </div>
      </details>
      <div class="flex flex-wrap items-center justify-end gap-3 border-t border-gray-100 px-6 py-4 dark:border-dark-700">
        <span v-if="dirty" class="mr-auto text-sm text-amber-600" role="status">{{ label('unsaved') }}</span>
        <button type="button" class="btn btn-secondary" @click="restore">{{ label('defaults') }}</button>
        <button type="button" class="btn btn-primary" :disabled="!dirty" @click="save">{{ label('save') }}</button>
      </div>
    </fieldset>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { apiClient } from '@/api/client'
import { list as listAccounts } from '@/api/admin/accounts'
import Toggle from '@/components/common/Toggle.vue'
import { useAppStore } from '@/stores'
import { extractApiErrorMessage } from '@/utils/apiError'

const groups = [
  { name: 'queue', fields: [
    { key: 'key_enabled', kind: 'toggle' },
    { key: 'key_limit', kind: 'number', min: 1, max: 10000 },
    { key: 'key_waiting', kind: 'number', min: 0, max: 10000 },
    { key: 'key_wait_seconds', kind: 'number', min: 1, max: 300 },
    { key: 'key_heartbeat', kind: 'toggle' },
  ] },
  { name: 'stream', fields: [
    { key: 'header_keepalive', kind: 'toggle' },
    { key: 'heartbeat', kind: 'number', min: 0, max: 30 },
    { key: 'stream_timeout', kind: 'number', min: 0, max: 300 },
    { key: 'force_http', kind: 'toggle' },
  ] },
  { name: 'cache', fields: [
    { key: 'cache_enabled', kind: 'toggle' },
    { key: 'cache_hosts', kind: 'list' },
    { key: 'gzip_mode', kind: 'mode' },
    { key: 'gzip_hosts', kind: 'list' },
    { key: 'incremental_enabled', kind: 'toggle' },
    { key: 'incremental_targets', kind: 'list' },
  ] },
  { name: 'routing', fields: [
    { key: 'sticky', kind: 'toggle' },
    { key: 'sticky_seconds', kind: 'number', min: 1, max: 604800 },
    { key: 'escape', kind: 'toggle' },
    { key: 'slow_ms', kind: 'number', min: 1, max: 600000 },
    { key: 'slow_count', kind: 'number', min: 1, max: 5 },
    { key: 'error_percent', kind: 'number', min: 0, max: 100 },
    { key: 'sample_seconds', kind: 'number', min: 1, max: 86400 },
    { key: 'overload', kind: 'toggle' },
    { key: 'overload_seconds', kind: 'number', min: 1, max: 3600 },
    { key: 'max_switches', kind: 'number', min: 1, max: 100 },
  ] },
  { name: 'pool', fields: [
    { key: 'keep_alive', kind: 'toggle' },
    { key: 'idle_seconds', kind: 'number', min: 1, max: 3600 },
    { key: 'max_idle', kind: 'number', min: 1, max: 100000 },
    { key: 'idle_per_host', kind: 'number', min: 1, max: 100000 },
    { key: 'connections_per_host', kind: 'number', min: 0, max: 100000 },
    { key: 'transport_hosts', kind: 'list' },
    { key: 'ws_router', kind: 'toggle' },
    { key: 'ws_key_limit', kind: 'number', min: 0, max: 100000 },
  ] },
] as const

type Field = typeof groups[number]['fields'][number]
type Keys<K> = Extract<Field, { kind: K }>['key']
type Values = Record<Keys<'toggle'>, boolean> & Record<Keys<'number'>, number> &
  Record<Keys<'list'>, string[]> & { gzip_mode: 'auto' | 'off' | 'list' }
interface Settings { version: number; values: Values; defaults: Values }
const examples: Record<Keys<'list'>, string> = {
  cache_hosts: 'relay.example.com', gzip_hosts: 'relay.example.com',
  incremental_targets: 'relay.example.com/model', transport_hosts: 'relay.example.com=http2/2',
}
const listKeys = Object.keys(examples) as Keys<'list'>[]
const { t } = useI18n()
const label = (key: string) => t('admin.settings.features.tuning.' + key)
const app = useAppStore()
const url = '/admin/settings/gateway-tuning'
const saved = ref<Settings>()
const draft = ref<Values>()
const rules = ref({ ...examples })
const hosts = ref<string[]>([])
const reading = ref(false)
const busy = ref(false)
const failure = ref('')

function fill(values: Values) {
  draft.value = { ...values }
  for (const key of listKeys) rules.value[key] = (values[key] ?? []).join('\n')
}
function restore() {
  if (saved.value) fill(saved.value.defaults)
}
function lines(text: string) {
  return [...new Set(text.split(/[\n,，]/).map(line => line.trim()).filter(Boolean))]
}
const payload = computed(() => {
  if (!draft.value) return
  const values = { ...draft.value }
  for (const key of listKeys) values[key] = lines(rules.value[key])
  return values
})
const dirty = computed(() => JSON.stringify(payload.value) !== JSON.stringify(saved.value?.values))

async function load() {
  failure.value = ''
  try {
    saved.value = (await apiClient.get<Settings>(url)).data
    fill(saved.value.values)
  } catch (error) {
    failure.value = extractApiErrorMessage(error, t('common.error'))
  }
}

async function save() {
  if (busy.value) return false
  if (!dirty.value || !saved.value || !payload.value) return true
  const values = payload.value
  for (const group of groups) {
    for (const field of group.fields) {
      if (field.kind !== 'number') continue
      const value = values[field.key]
      if (!Number.isFinite(value) || value < field.min || value > field.max ||
          (field.key !== 'error_percent' && !Number.isInteger(value))) {
        app.showError(label(field.key) + ' · ' + field.min + '–' + field.max)
        return false
      }
    }
  }
  const missingList = [
    values.cache_enabled && !values.cache_hosts.length && 'cache_hosts',
    values.incremental_enabled && !values.incremental_targets.length && 'incremental_targets',
    values.gzip_mode === 'list' && !values.gzip_hosts.length && 'gzip_hosts',
  ].find(Boolean)
  if (missingList) {
    app.showError(label(missingList) + ' · ' + label('invalid'))
    return false
  }
  if (values.heartbeat < 5 && (values.heartbeat > 0 || values.header_keepalive || values.key_heartbeat)) {
    app.showError(label('heartbeat_hint'))
    return false
  }
  if (values.stream_timeout > 0 && values.stream_timeout < 30) {
    app.showError(label('stream_timeout_hint'))
    return false
  }
  busy.value = true
  try {
    saved.value = (await apiClient.put<Settings>(url, { version: saved.value.version, values })).data
    fill(saved.value.values)
    app.showSuccess(label('saved'))
    return true
  } catch (error) {
    app.showError(extractApiErrorMessage(error, label('invalid')))
    return false
  } finally {
    busy.value = false
  }
}

async function loadHosts() {
  reading.value = true
  try {
    const found = new Set<string>()
    for (let page = 1; ; page++) {
      const result = await listAccounts(page, 100, { platform: 'openai', type: 'apikey' })
      for (const account of result.items) {
        const base = account.credentials?.base_url
        if (typeof base !== 'string' || !base) continue
        try {
          const url = new URL(base)
          if (['http:', 'https:'].includes(url.protocol)) found.add(url.host)
        } catch { continue }
      }
      if (page >= result.pages || !result.items.length) break
    }
    hosts.value = [...found].sort()
    if (!found.size) app.showError(label('empty'))
  } catch (error) {
    app.showError(extractApiErrorMessage(error, t('common.error')))
  } finally {
    reading.value = false
  }
}

function insertHost(key: Keys<'list'>, event: Event) {
  const select = event.target as HTMLSelectElement
  if (!select.value) return
  const url = new URL('https://' + select.value)
  let rule = url.hostname
  if (key === 'transport_hosts') rule += '=http2'
  if (key === 'incremental_targets') rule = url.host + '/'
  rules.value[key] = lines(rules.value[key] + '\n' + rule).join('\n')
  select.value = ''
}

onMounted(load)
defineExpose({ save })
</script>
