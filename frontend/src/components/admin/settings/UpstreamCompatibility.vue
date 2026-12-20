<template>
  <details class="border-t border-gray-100 dark:border-dark-700" @toggle="expanded = ($event.target as HTMLDetailsElement).open">
    <summary class="cursor-pointer px-6 py-4 font-medium text-gray-800 dark:text-gray-100">{{ label('probe_title') }}</summary>
    <div v-if="expanded" class="space-y-3 px-6 pb-6 text-sm">
      <p class="text-gray-600 dark:text-gray-300">{{ label('probe_hint') }}</p>
      <div class="flex flex-wrap items-center gap-2">
        <button type="button" class="btn btn-secondary btn-sm" :disabled="reading || running" @click="emit('reload')">
          {{ label(reading ? 'loading_hosts' : 'probe_load') }}
        </button>
        <input v-model.trim="model" class="input w-60 max-w-full" maxlength="256" :disabled="running"
          :aria-label="label('incremental_model')" :placeholder="label('incremental_model')" />
        <button v-if="running" type="button" class="btn btn-secondary btn-sm" @click="controller?.abort()">{{ label('probe_stop') }}</button>
        <button v-else-if="targets.length" type="button" class="btn btn-secondary btn-sm" :disabled="!ready" @click="run(targets)">
          {{ t(prefix + 'probe_all', { count: targets.length, requests: targets.length * 3 }) }}
        </button>
      </div>
      <p v-if="loaded && !reading && !targets.length" role="status">{{ label('probe_empty') }}</p>
      <p v-if="model && !valid" role="alert" class="text-red-600">{{ label('invalid_model') }}</p>
      <div v-if="targets.length" class="max-h-80 overflow-auto rounded-lg border border-gray-200 dark:border-dark-700">
        <table class="w-full text-left text-xs">
          <thead class="sticky top-0 bg-gray-50 dark:bg-dark-800">
            <tr><th v-for="key in ['probe_account', 'probe_stream', 'probe_gzip', 'probe_resume', 'probe_time', 'probe_action']" :key="key" class="p-2">{{ label(key) }}</th></tr>
          </thead>
          <tbody class="divide-y divide-gray-100 dark:divide-dark-700">
            <tr v-for="target in targets" :key="target.id">
              <td class="p-2"><div class="font-medium">{{ target.host }}</div>{{ target.name }} · #{{ target.id }}</td>
              <td class="p-2">{{ protocolName(results[target.id]?.protocol) }} {{ status(results[target.id]?.baseline) }}</td>
              <td class="p-2">{{ status(results[target.id]?.gzip) }}</td>
              <td class="p-2">{{ status(results[target.id]?.continuation) }}</td>
              <td class="p-2">{{ results[target.id]?.time || '—' }}</td>
              <td class="p-2">
                <button type="button" class="btn btn-secondary btn-sm whitespace-nowrap" :disabled="!ready" @click="run([target])">
                  {{ label(current === target.id ? 'probe_running' : 'probe_run') }}
                </button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <template v-if="Object.keys(results).length">
        <p class="text-gray-600 dark:text-gray-300">{{ label('probe_apply_hint') }}</p>
        <button type="button" class="btn btn-secondary btn-sm" :disabled="!ready || !ruleCount" @click="emit('apply', recommendations)">
          {{ t(prefix + 'probe_apply', { count: ruleCount }) }}
        </button>
      </template>
    </div>
  </details>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { apiClient } from '@/api/client'

export interface ProbeTarget { id: number; name: string; host: string; hostname: string }
export interface Recommendations { transport_hosts: string[]; gzip_hosts: string[]; incremental_targets: string[] }
interface Result { host: string; protocol: string; baseline: string; gzip: string; continuation: string }
const props = defineProps<{ targets: ProbeTarget[]; reading: boolean; loaded: boolean; gzipList: boolean }>()
const emit = defineEmits<{ reload: []; running: [boolean]; apply: [Recommendations] }>()
const { t } = useI18n()
const prefix = 'admin.settings.features.tuning.'
const label = (key: string) => t(prefix + key)
const model = ref('')
const expanded = ref(false)
const valid = computed(() => !!model.value && !/[?#@*,，\s\\\p{Cc}]/u.test(model.value))
const results = ref<Record<number, Result & { time: string }>>({})
const controller = shallowRef<AbortController>()
const current = ref<number>()
const running = computed(() => !!controller.value)
const ready = computed(() => valid.value && !props.reading && !running.value)
watch([model, () => props.targets], () => { results.value = {} })
onBeforeUnmount(() => controller.value?.abort())

function protocolName(protocol?: string) {
  if (protocol === 'http2') return 'HTTP/2'
  if (protocol === 'http1') return 'HTTP/1.1'
  return ''
}

function status(value?: string) {
  if (!value) return '—'
  if (/^http_\d{3}$/.test(value)) return 'HTTP ' + value.slice(5)
  return label('probe_' + value)
}

async function run(targets: ProbeTarget[]) {
  if (!ready.value) return
  const batch = new AbortController()
  controller.value = batch
  // A stopped batch must not use previous passes for accounts it never reached.
  for (const target of targets) delete results.value[target.id]
  emit('running', true)
  try {
    for (const target of targets) {
      if (batch.signal.aborted) break
      current.value = target.id
      let result: Result
      try {
        const { data } = await apiClient.post<Result>('/admin/accounts/' + target.id + '/upstream-compatibility',
          { model: model.value }, { signal: batch.signal, timeout: 65000 })
        if (data.host !== target.host) throw new Error('Account changed')
        result = data
      } catch {
        if (batch.signal.aborted) break
        result = { host: target.host, protocol: '', baseline: 'failed', gzip: 'skipped', continuation: 'skipped' }
      }
      if (batch.signal.aborted) break
      results.value[target.id] = { ...result, time: new Date().toLocaleTimeString() }
    }
  } finally {
    current.value = undefined
    controller.value = undefined
    emit('running', false)
  }
}

// Protocol and gzip rules cover all ports. Continuation rules cover only the exact host:port and model.
const recommendations = computed<Recommendations>(() => {
  const approved: Recommendations = { transport_hosts: [], gzip_hosts: [], incremental_targets: [] }
  const byHostname = new Map<string, ProbeTarget[]>()
  const byHost = new Map<string, ProbeTarget[]>()
  for (const target of props.targets) {
    for (const [group, key] of [[byHostname, target.hostname], [byHost, target.host]] as const) {
      if (!group.has(key)) group.set(key, [])
      group.get(key)!.push(target)
    }
  }
  for (const [host, accounts] of byHostname) {
    const rows = accounts.map(account => results.value[account.id])
    if (!rows.every(row => row?.baseline === 'ok')) continue
    if (rows.every(row => row.protocol === 'http2')) approved.transport_hosts.push(host + '=http2')
    if (rows.every(row => row.protocol === 'http1')) approved.transport_hosts.push(host + '=http1')
    if (props.gzipList && rows.every(row => row.gzip === 'ok')) approved.gzip_hosts.push(host)
  }
  for (const [host, accounts] of byHost) {
    if (accounts.every(account => results.value[account.id]?.continuation === 'ok')) {
      approved.incremental_targets.push(host + '/' + model.value)
    }
  }
  return approved
})
const ruleCount = computed(() => recommendations.value.transport_hosts.length + recommendations.value.gzip_hosts.length + recommendations.value.incremental_targets.length)
</script>
