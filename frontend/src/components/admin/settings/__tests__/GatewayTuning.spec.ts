import { flushPromises, mount } from '@vue/test-utils'
import { expect, it, vi } from 'vitest'
import { createI18n } from 'vue-i18n'
import GatewayTuning from '../GatewayTuning.vue'
import admin from '@/i18n/locales/zh/admin/settings'

const api = vi.hoisted(() => ({ get: vi.fn(), put: vi.fn(), list: vi.fn() }))
vi.mock('@/api/client', () => ({ apiClient: api }))
vi.mock('@/api/admin/accounts', () => ({ list: api.list }))
vi.mock('@/stores', () => ({ useAppStore: () => ({ showSuccess: vi.fn(), showError: vi.fn() }) }))

it('retains the per-key limit and host rules across switches and saves only edits', async () => {
  const values = {
    header_keepalive: false,
    heartbeat: 10,
    stream_timeout: 180,
    key_enabled: false,
    key_limit: 16,
    key_waiting: 1,
    key_wait_seconds: 1,
    key_heartbeat: false,
    max_switches: 1,
    cache_enabled: true,
    cache_hosts: [
      'relay.example.com'
    ],
    incremental_enabled: false,
    incremental_targets: [],
    gzip_mode: 'auto',
    gzip_hosts: [],
    transport_hosts: [],
    keep_alive: false,
    idle_seconds: 1,
    max_idle: 1,
    idle_per_host: 1,
    connections_per_host: 1,
    force_http: false,
    ws_router: false,
    ws_key_limit: 1,
    sticky: false,
    sticky_seconds: 1,
    escape: false,
    slow_ms: 1,
    slow_count: 1,
    error_percent: 1,
    sample_seconds: 1,
    overload: false,
    overload_seconds: 1
  }
  api.get.mockResolvedValue({ data: { version: 0, values, defaults: values } })
  api.list.mockResolvedValue({ items: [{ credentials: { base_url: 'https://second.example.com/v1' } }], pages: 1 })
  api.put.mockImplementation((_url, body) => ({ data: { ...body, version: 1, defaults: values } }))
  const i18n = createI18n({ legacy: false, locale: 'zh', messages: { zh: { admin } } })
  const wrapper = mount(GatewayTuning, { global: { plugins: [i18n], stubs: { RouterLink: true } } })
  await flushPromises()
  expect(wrapper.text()).toContain('单个 API Key 并发限制')
  expect(wrapper.text()).not.toContain('admin.settings.features.tuning.')
  expect(wrapper.get('button.btn-primary').attributes('disabled')).toBeDefined()
  await wrapper.get('#key_enabled').trigger('click')
  await wrapper.get('#key_limit').setValue('7')
  await wrapper.get('#key_enabled').trigger('click')
  await wrapper.get('#cache_enabled').trigger('click')
  await wrapper.get('button.btn-sm').trigger('click')
  await flushPromises()
  await wrapper.get('select[aria-label]').setValue('second.example.com')
  await wrapper.get('button.btn-primary').trigger('click')
  await flushPromises()
  expect(api.put).toHaveBeenCalledWith('/admin/settings/gateway-tuning', {
    version: 0, values: { ...values, key_limit: 7, cache_enabled: false, cache_hosts: ['relay.example.com', 'second.example.com'] },
  })
  expect(wrapper.get('button.btn-primary').attributes('disabled')).toBeDefined()
  wrapper.unmount()
})
