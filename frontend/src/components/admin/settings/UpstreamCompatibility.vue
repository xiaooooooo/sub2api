<template>
  <details class="border-t border-gray-100 dark:border-dark-700">
    <summary class="cursor-pointer px-6 py-4 font-medium text-gray-800 dark:text-gray-100">
      {{ label('observed_title') }} ({{ pauses.length }})
    </summary>
    <div class="space-y-3 px-6 pb-6 text-sm">
      <p class="text-gray-600 dark:text-gray-300">{{ label('observed_hint') }}</p>
      <button type="button" class="btn btn-secondary btn-sm" :disabled="refreshing" @click="emit('refresh')">
        {{ label('pauses_refresh') }}
      </button>
      <div v-if="pauses.length" class="max-h-72 overflow-auto">
        <table class="w-full text-left text-xs">
          <thead><tr>
            <th v-for="key in ['pause_feature', 'observed_scope', 'incremental_model', 'observed_status', 'observed_at', 'observed_expiry']" :key="key" class="p-2">{{ label(key) }}</th>
          </tr></thead>
          <tbody>
            <tr v-for="row in pauses" :key="JSON.stringify(row)">
              <td class="p-2">{{ pauseNames[row.feature] }}</td>
              <td class="p-2">{{ row.host }} <span v-if="row.account_id">#{{ row.account_id }}</span></td>
              <td class="p-2">{{ row.model || '—' }}</td>
              <td class="p-2">{{ statusName(row.status) }}</td>
              <td class="p-2">{{ new Date(row.observed_at).toLocaleString() }}</td>
              <td class="p-2">{{ row.status === 'fallback' ? new Date(row.until).toLocaleString() : '—' }}</td>
            </tr>
          </tbody>
        </table>
      </div>
      <p v-else role="status">{{ label('pauses_empty') }}</p>
    </div>
  </details>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'

const pauseNames = { http2: 'HTTP/2', gzip: 'Gzip', cache: 'prompt_cache_key' }
const statusName = (status: string) => status === 'http1' ? 'HTTP/1.1' : status === 'http2' ? 'HTTP/2' : label('status_' + status)
export interface Pause { feature: keyof typeof pauseNames; host: string; account_id?: number; model?: string; status: string; observed_at: string; until: string }
defineProps<{ pauses: Pause[]; refreshing: boolean }>()
const emit = defineEmits<{ refresh: [] }>()
const { t } = useI18n()
const label = (key: string) => t('admin.settings.features.tuning.' + key)
</script>
