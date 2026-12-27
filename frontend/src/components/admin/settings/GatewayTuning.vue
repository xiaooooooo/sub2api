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
      <UpstreamCompatibility :pauses="saved?.pauses ?? []" :refreshing="refreshing" @refresh="refreshPauses" />
      <details v-for="group in groups" :key="group.name" :open="group.name === 'queue'"
        class="border-t border-gray-100 dark:border-dark-700">
        <summary class="cursor-pointer px-6 py-4 font-medium text-gray-800 dark:text-gray-100">{{ label(group.name) }}</summary>
        <div class="space-y-5 px-6 pb-6">
          <section v-if="group.name === 'cache' && draft" class="space-y-4 rounded-lg border border-gray-200 p-4 dark:border-dark-700">
            <div class="flex items-center justify-between gap-4">
              <div>
                <label for="prompt_cache_enabled" class="text-sm font-medium text-gray-800 dark:text-gray-200">{{ label('prompt_cache_enabled') }}</label>
                <p id="prompt_cache_enabled-hint" class="mt-1 max-w-2xl text-xs leading-5 text-gray-500 dark:text-gray-400">{{ label('prompt_cache_enabled_hint') }}</p>
              </div>
              <Toggle id="prompt_cache_enabled" v-model="draft.prompt_cache.enabled"
                :aria-label="label('prompt_cache_enabled')" aria-describedby="prompt_cache_enabled-hint" />
            </div>
            <details>
              <summary class="cursor-pointer text-sm font-medium text-gray-700 dark:text-gray-200">{{ label('prompt_cache_options') }}</summary>
              <div class="mt-4 space-y-5">
                <div v-for="key in promptCacheToggles" :key="key" class="flex items-center justify-between gap-4">
                  <div>
                    <label :for="'prompt_cache_' + key" class="text-sm font-medium text-gray-800 dark:text-gray-200">{{ label('prompt_cache_' + key) }}</label>
                    <p :id="'prompt_cache_' + key + '-hint'" class="mt-1 max-w-2xl text-xs leading-5 text-gray-500 dark:text-gray-400">{{ label('prompt_cache_' + key + '_hint') }}</p>
                  </div>
                  <Toggle :id="'prompt_cache_' + key" v-model="draft.prompt_cache[key]"
                    :aria-label="label('prompt_cache_' + key)" :aria-describedby="'prompt_cache_' + key + '-hint'" />
                </div>
                <div v-for="field in promptCacheNumbers" :key="field.key" class="flex items-center justify-between gap-4">
                  <div>
                    <label :for="'prompt_cache_' + field.key" class="text-sm font-medium text-gray-800 dark:text-gray-200">{{ label('prompt_cache_' + field.key) }}</label>
                    <p :id="'prompt_cache_' + field.key + '-hint'" class="mt-1 max-w-2xl text-xs leading-5 text-gray-500 dark:text-gray-400">{{ label('prompt_cache_' + field.key + '_hint') }}</p>
                  </div>
                  <input :id="'prompt_cache_' + field.key" v-model.number="draft.prompt_cache[field.key]" type="number"
                    class="input w-28 shrink-0" required :min="field.min" :max="field.max"
                    :aria-describedby="'prompt_cache_' + field.key + '-hint'" />
                </div>
                <div class="flex items-center justify-between gap-4">
                  <div>
                    <label for="prompt_cache_anthropic_ttl" class="text-sm font-medium text-gray-800 dark:text-gray-200">{{ label('prompt_cache_anthropic_ttl') }}</label>
                    <p id="prompt_cache_anthropic_ttl-hint" class="mt-1 max-w-2xl text-xs leading-5 text-gray-500 dark:text-gray-400">{{ label('prompt_cache_anthropic_ttl_hint') }}</p>
                  </div>
                  <select id="prompt_cache_anthropic_ttl" v-model="draft.prompt_cache.anthropic_ttl" class="input w-auto shrink-0">
                    <option value="5m">{{ label('prompt_cache_ttl_5m') }}</option>
                    <option value="1h">{{ label('prompt_cache_ttl_1h') }}</option>
                  </select>
                </div>
              </div>
            </details>
          </section>
          <p v-if="group.name === 'cache'" class="text-xs text-gray-500 dark:text-gray-400">
            {{ label('note') }}
            <router-link to="/admin/accounts" class="text-primary-600 hover:underline">{{ label('link') }} →</router-link>
          </p>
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
            <div v-else role="group" :aria-label="label(field.key)" class="space-y-2">
              <button type="button" class="btn btn-secondary btn-sm" :disabled="reading"
                :aria-expanded="activeList === field.key" @click="togglePicker(field.key)">
                {{ label(activeList === field.key ? 'collapse' : hosts.length ? 'choose_hosts' : 'import') }}
              </button>
              <div v-if="activeList === field.key" class="space-y-3 rounded-lg border border-gray-200 p-3 dark:border-dark-700">
                <div class="flex flex-wrap items-center gap-2">
                  <span class="mr-auto text-xs text-gray-500 dark:text-gray-400" role="status">
                    {{ t('admin.settings.features.tuning.selected_hosts', { count: selectedHosts.size, total: candidates.length }) }}
                  </span>
                  <button type="button" class="btn btn-secondary btn-sm" :disabled="reading || !candidates.length"
                    @click="selectedHosts = new Set(candidates)">{{ label('select_all') }}</button>
                  <button type="button" class="btn btn-secondary btn-sm" :disabled="!selectedHosts.size"
                    @click="selectedHosts.clear()">{{ label('clear_selection') }}</button>
                  <button type="button" class="btn btn-secondary btn-sm" :disabled="reading" @click="loadHosts">
                    {{ label(reading ? 'loading_hosts' : 'refresh_hosts') }}
                  </button>
                </div>
                <div class="grid max-h-40 gap-1 overflow-y-auto sm:grid-cols-2">
                  <label v-for="host in candidates" :key="host" class="flex min-w-0 items-center gap-2 rounded p-1 text-sm">
                    <input v-model="selectedHosts" type="checkbox" :value="host" :disabled="reading" />
                    <span class="break-all">{{ host }}</span>
                  </label>
                </div>
                <div v-if="candidates.length" class="flex flex-wrap items-center gap-3">
                  <select v-if="field.key === 'transport_hosts'" v-model="transportMode"
                    :aria-label="label('transport_batch_mode')" class="input w-auto">
                    <option v-for="mode in transportModes" :key="mode" :value="mode">
                      {{ label('transport_mode_' + mode.replace('/', '_')) }}
                    </option>
                  </select>
                  <label v-if="field.key === 'transport_hosts'" class="flex items-center gap-2 text-sm">
                    <input v-model="keepExisting" type="checkbox" />{{ label('keep_existing') }}
                  </label>
                  <input v-if="field.key === 'incremental_targets'" v-model.trim="incrementalModel" class="input w-56"
                    :aria-label="label('incremental_model')" :placeholder="label('incremental_model')" />
                  <button type="button" class="btn btn-secondary btn-sm"
                    :disabled="reading || !selectedHosts.size || (field.key === 'incremental_targets' && !validModel)"
                    @click="insertSelectedHosts(field.key)">{{ label(keepExisting ? 'add_selected' : 'replace_selected') }}</button>
                  <span v-if="field.key === 'incremental_targets' && incrementalModel && !validModel"
                    class="text-xs text-red-600" role="alert">{{ label('invalid_model') }}</span>
                </div>
                <p v-else-if="!reading" class="text-xs text-gray-500">{{ label('empty') }}</p>
              </div>
              <textarea :id="field.key" v-model="rules[field.key]" class="input font-mono text-sm" rows="3" spellcheck="false"
                @blur="rules[field.key] = normalizeRules(field.key, rules[field.key]).join('\n')"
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
import UpstreamCompatibility, { type Pause } from './UpstreamCompatibility.vue'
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
    { key: 'cache_auto', kind: 'toggle' },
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
    { key: 'h2_fallback', kind: 'toggle' },
    { key: 'ws_router', kind: 'toggle' },
    { key: 'ws_key_limit', kind: 'number', min: 0, max: 100000 },
  ] },
] as const

type Field = typeof groups[number]['fields'][number]
type Keys<K> = Extract<Field, { kind: K }>['key']
interface PromptCacheValues {
  enabled: boolean
  domain_routing: boolean
  model_pinning: boolean
  tools_sort: boolean
  anthropic_auto: boolean
  openai_auto: boolean
  overflow: boolean
  cold_anchor: boolean
  cold_wait: boolean
  metrics: boolean
  sticky_ttl: number
  min_tokens: number
  circuit_failures: number
  cold_wait_max_ms: number
  anthropic_ttl: '5m' | '1h'
}
const defaultPromptCache: PromptCacheValues = {
  enabled: false, domain_routing: false, model_pinning: false, tools_sort: false,
  anthropic_auto: false, openai_auto: false, overflow: false, cold_anchor: false,
  cold_wait: false, metrics: false, sticky_ttl: 600, min_tokens: 1024,
  circuit_failures: 3, cold_wait_max_ms: 300, anthropic_ttl: '5m',
}
const promptCacheToggles = [
  'domain_routing', 'model_pinning', 'tools_sort', 'anthropic_auto', 'openai_auto',
  'overflow', 'cold_anchor', 'cold_wait', 'metrics',
] as const satisfies readonly (keyof PromptCacheValues)[]
const promptCacheNumbers = [
  { key: 'sticky_ttl', min: 1, max: 86400 },
  { key: 'min_tokens', min: 1, max: 1000000 },
  { key: 'circuit_failures', min: 1, max: 100 },
  { key: 'cold_wait_max_ms', min: 1, max: 500 },
] as const satisfies readonly { key: keyof PromptCacheValues; min: number; max: number }[]
type Values = Record<Keys<'toggle'>, boolean> & Record<Keys<'number'>, number> &
  Record<Keys<'list'>, string[]> & { gzip_mode: 'auto' | 'off' | 'list'; prompt_cache: PromptCacheValues }
interface Settings { version: number; values: Values; defaults: Values; pauses?: Pause[] }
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
const httpsHosts = ref<string[]>([])
const activeList = ref<Keys<'list'>>()
const candidates = computed(() => activeList.value === 'incremental_targets' ? httpsHosts.value : hosts.value)
const selectedHosts = ref(new Set<string>())
const keepExisting = ref(true)
const transportModes = ['http1', 'http2', 'http2/2', 'http2/4'] as const
const transportMode = ref<(typeof transportModes)[number]>('http2')
const incrementalModel = ref('')
const validModel = computed(() => incrementalModel.value.length > 0 && !/[?#@*,，\s\\\p{Cc}]/u.test(incrementalModel.value))
const reading = ref(false)
const busy = ref(false)
const failure = ref('')
const refreshing = ref(false)

async function refreshPauses() {
  refreshing.value = true
  try {
    const { data } = await apiClient.get<Settings>(url)
    if (saved.value) saved.value.pauses = data.pauses
  } catch (error) {
    app.showError(extractApiErrorMessage(error, t('common.error')))
  } finally {
    refreshing.value = false
  }
}

function resetSelection() {
  selectedHosts.value.clear()
  keepExisting.value = true
  incrementalModel.value = ''
  transportMode.value = 'http2'
}

function fill(values: Values) {
  resetSelection()
  draft.value = { ...values, prompt_cache: { ...defaultPromptCache, ...values.prompt_cache } }
  for (const key of listKeys) rules.value[key] = (values[key] ?? []).join('\n')
}
function restore() {
  if (saved.value) fill(saved.value.defaults)
}

function normalizeRules(key: Keys<'list'>, text: string) {
  const unique = new Map<string, string>()
  for (const raw of text.split(/[\n,，]/)) {
    const line = raw.trim()
    if (!line) continue
    let rule = line.toLowerCase()
    let identity = rule
    if (key === 'transport_hosts') {
      rule = rule.replace(/\s*=\s*/, '=')
      identity = rule.split('=')[0]
    } else if (key === 'incremental_targets') {
      const separator = line.indexOf('/')
      if (separator >= 0) rule = rule.slice(0, separator) + line.slice(separator)
      identity = rule
    }
    if (!unique.has(identity)) unique.set(identity, rule)
  }
  return [...unique.values()]
}

const payload = computed(() => {
  if (!draft.value) return
  const values = { ...draft.value }
  for (const key of listKeys) values[key] = normalizeRules(key, rules.value[key])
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
  for (const key of listKeys) {
    if (!withinLimits(key, values[key])) return false
  }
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
  for (const field of promptCacheNumbers) {
    const value = values.prompt_cache[field.key]
    if (!Number.isInteger(value) || value < field.min || value > field.max) {
      app.showError(label('prompt_cache_' + field.key) + ' · ' + field.min + '–' + field.max)
      return false
    }
  }
  const missingList = [
    values.cache_enabled && !values.cache_auto && !values.cache_hosts.length && 'cache_hosts',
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

function togglePicker(key: Keys<'list'>) {
  resetSelection()
  activeList.value = activeList.value === key ? undefined : key
  if (activeList.value && !hosts.value.length) void loadHosts()
}

async function loadHosts() {
  reading.value = true
  try {
    const found = new Set<string>()
    const secure = new Set<string>()
    for (let page = 1; ; page++) {
      const result = await listAccounts(page, 100, { platform: 'openai', type: 'apikey', lite: '1' })
      for (const account of result.items) {
        const base = account.credentials?.base_url
        if (!base && !account.parent_account_id) {
          found.add('api.openai.com')
          continue
        }
        if (typeof base !== 'string') continue
        try {
          const endpoint = new URL(base)
          if (!['http:', 'https:'].includes(endpoint.protocol)) continue
          const hostname = endpoint.hostname.replace(/^\[|\]$/g, '')
          found.add(hostname)
          if (endpoint.protocol === 'https:') {
            const explicit443 = /^https:\/\/[^/?#]+:443(?:[/?#]|$)/i.test(base.trim())
            secure.add(explicit443 ? endpoint.hostname + ':443' : endpoint.host)
          }
        } catch { continue }
      }
      if (page >= result.pages || !result.items.length) break
    }
    hosts.value = [...found].sort()
    httpsHosts.value = [...secure].sort()
    resetSelection()
  } catch (error) {
    app.showError(extractApiErrorMessage(error, t('common.error')))
  } finally {
    reading.value = false
  }
}

function withinLimits(key: Keys<'list'>, entries: string[]) {
  const encoder = new TextEncoder()
  if (entries.length > 500 || entries.some(rule => encoder.encode(rule).length > 512)) {
    app.showError(label(key) + ' · ' + label('rule_limits'))
    return false
  }
  return true
}

function insertSelectedHosts(key: Keys<'list'>) {
  const additions = Array.from(selectedHosts.value, host => {
    if (key === 'transport_hosts') return host + '=' + transportMode.value
    if (key === 'incremental_targets') return host + '/' + incrementalModel.value
    return host
  })
  const existing = rules.value[key]
  const lines = keepExisting.value ? [existing, ...additions] : [...additions, existing]
  const merged = normalizeRules(key, lines.join('\n'))
  if (!withinLimits(key, merged)) return
  const updated = merged.join('\n')
  if (updated === existing) app.showInfo(label('already_added'))
  rules.value[key] = updated
  keepExisting.value = true
  selectedHosts.value.clear()
}

onMounted(load)
defineExpose({ save })
</script>
