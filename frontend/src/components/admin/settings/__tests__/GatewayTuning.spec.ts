import { flushPromises, mount } from '@vue/test-utils'
import { expect, it, vi } from 'vitest'
import { createI18n } from 'vue-i18n'
import GatewayTuning from '../GatewayTuning.vue'
import admin from '@/i18n/locales/zh/admin/settings'

const api = vi.hoisted(() => ({ get: vi.fn(), put: vi.fn(), list: vi.fn(), post: vi.fn() }))
vi.mock('@/api/client', () => ({ apiClient: api }))
vi.mock('@/api/admin/accounts', () => ({ list: api.list }))
const app = vi.hoisted(() => ({ showSuccess: vi.fn(), showError: vi.fn(), showInfo: vi.fn() }))
vi.mock('@/stores', () => ({ useAppStore: () => app }))

function page(bases: string[], pages = 1) {
  return { items: bases.map((base_url, i) => ({ id: i + 1, name: 'test', credentials: { base_url } })), pages }
}

async function setup(transport: string[] = []) {
  vi.clearAllMocks()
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
    cache_auto: false,
    cache_hosts: [
      'relay.example.com'
    ],
    incremental_enabled: false,
    incremental_targets: [],
    gzip_mode: 'auto',
    gzip_hosts: [],
    transport_hosts: transport,
    keep_alive: false,
    idle_seconds: 1,
    max_idle: 1,
    idle_per_host: 1,
    connections_per_host: 1,
    force_http: false,
    h2_fallback: true,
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
    overload_seconds: 1,
    prompt_cache: {
      enabled: false,
      domain_routing: false,
      model_pinning: false,
      tools_sort: false,
      anthropic_auto: false,
      openai_auto: false,
      overflow: false,
      cold_anchor: false,
      cold_wait: false,
      metrics: false,
      sticky_ttl: 600,
      min_tokens: 1024,
      circuit_failures: 3,
      cold_wait_max_ms: 300,
      anthropic_ttl: '5m',
    }
  }
  api.get.mockResolvedValue({ data: { version: 0, values, defaults: values } })
  api.list.mockResolvedValue(page(['https://second.example.com/v1']))
  api.put.mockImplementation((_url, body) => ({ data: { ...body, version: 1, defaults: values } }))
  const i18n = createI18n({ legacy: false, locale: 'zh', messages: { zh: { admin } } })
  const wrapper = mount(GatewayTuning, { global: { plugins: [i18n], stubs: { RouterLink: true } } })
  await flushPromises()
  async function open(key: string) {
    await wrapper.get('#' + key).element.parentElement!.querySelector('button')!.click()
    await flushPromises()
  }
  function button(name: string) {
    const match = wrapper.findAll('button').find(item => item.text() === name)
    if (!match) throw new Error('Missing button ' + name)
    return match
  }
  return { wrapper, values, open, button, i18n }
}

it('preserves Prompt Cache child settings across disabling, saving and reloading the master switch', async () => {
  const { wrapper, values, button, i18n } = await setup()
  let version = 0
  api.put.mockImplementation((_url, body) => ({ data: { ...body, version: ++version, defaults: values } }))
  await wrapper.get('#prompt_cache_enabled').trigger('click')
  for (const key of ['domain_routing', 'model_pinning', 'tools_sort', 'anthropic_auto', 'openai_auto', 'metrics']) {
    await wrapper.get('#prompt_cache_' + key).trigger('click')
  }
  await wrapper.get('#prompt_cache_sticky_ttl').setValue('3600')
  await wrapper.get('#prompt_cache_min_tokens').setValue('2048')
  await wrapper.get('#prompt_cache_circuit_failures').setValue('5')
  await wrapper.get('#prompt_cache_cold_wait_max_ms').setValue('450')
  await wrapper.get('#prompt_cache_anthropic_ttl').setValue('1h')
  const enabled = {
    ...values.prompt_cache, enabled: true, domain_routing: true, model_pinning: true,
    tools_sort: true, anthropic_auto: true, openai_auto: true, metrics: true,
    sticky_ttl: 3600, min_tokens: 2048, circuit_failures: 5, cold_wait_max_ms: 450, anthropic_ttl: '1h',
  }
  await button('保存网关设置').trigger('click')
  await flushPromises()
  expect(api.put).toHaveBeenLastCalledWith('/admin/settings/gateway-tuning', {
    version: 0, values: { ...values, prompt_cache: enabled },
  })

  await wrapper.get('#prompt_cache_enabled').trigger('click')
  await button('保存网关设置').trigger('click')
  await flushPromises()
  const disabledValues = { ...values, prompt_cache: { ...enabled, enabled: false } }
  expect(api.put).toHaveBeenLastCalledWith('/admin/settings/gateway-tuning', { version: 1, values: disabledValues })
  wrapper.unmount()

  api.get.mockResolvedValue({ data: { version: 2, values: disabledValues, defaults: values } })
  const reloaded = mount(GatewayTuning, { global: { plugins: [i18n], stubs: { RouterLink: true } } })
  await flushPromises()
  expect(reloaded.get('#prompt_cache_enabled').attributes('aria-checked')).toBe('false')
  expect(reloaded.get('#prompt_cache_openai_auto').attributes('aria-checked')).toBe('true')
  expect(reloaded.get<HTMLInputElement>('#prompt_cache_sticky_ttl').element.value).toBe('3600')
  expect(reloaded.get<HTMLSelectElement>('#prompt_cache_anthropic_ttl').element.value).toBe('1h')
  expect(reloaded.get('button.btn-primary').attributes('disabled')).toBeDefined()
  await reloaded.get('#prompt_cache_enabled').trigger('click')
  await reloaded.get('button.btn-primary').trigger('click')
  await flushPromises()
  expect(api.put).toHaveBeenLastCalledWith('/admin/settings/gateway-tuning', {
    version: 2, values: { ...values, prompt_cache: enabled },
  })
  reloaded.unmount()
})

it.each([
  ['sticky_ttl', '0'],
  ['sticky_ttl', '86401'],
  ['min_tokens', '1000001'],
  ['circuit_failures', '0'],
  ['cold_wait_max_ms', '501'],
  ['cold_wait_max_ms', '1.5'],
])('rejects an invalid Prompt Cache value for %s=%s', async (key, value) => {
  const { wrapper, button } = await setup()
  await wrapper.get('#prompt_cache_' + key).setValue(value)
  await button('保存网关设置').trigger('click')
  await flushPromises()
  expect(api.put).not.toHaveBeenCalled()
  expect(app.showError).toHaveBeenCalledOnce()
  wrapper.unmount()
})

it('retains the per-key limit and host rules across switches and saves only edits', async () => {
  const { wrapper, values, open, button } = await setup()
  expect(wrapper.text()).toContain('单个 API Key 并发限制')
  expect(wrapper.text()).not.toContain('admin.settings.features.tuning.')
  expect(wrapper.get('button.btn-primary').attributes('disabled')).toBeDefined()
  await wrapper.get('#key_enabled').trigger('click')
  await wrapper.get('#key_limit').setValue('7')
  await wrapper.get('#key_enabled').trigger('click')
  await wrapper.get('#cache_enabled').trigger('click')
  await open('cache_hosts')
  await button('一键全选').trigger('click')
  await button('添加选中域名').trigger('click')
  expect(api.put).not.toHaveBeenCalled()
  await wrapper.get('button.btn-primary').trigger('click')
  await flushPromises()
  expect(api.put).toHaveBeenCalledWith('/admin/settings/gateway-tuning', {
    version: 0, values: { ...values, key_limit: 7, cache_enabled: false, cache_hosts: ['relay.example.com', 'second.example.com'] },
  })
  expect(wrapper.get('button.btn-primary').attributes('disabled')).toBeDefined()
  wrapper.unmount()
})

it('shares paged lightweight hosts but isolates selection, supports clearing, reloading and individual picks', async () => {
  const { wrapper, open, button } = await setup()
  api.list.mockResolvedValueOnce(page(['https://A.example:8443/v1', 'bad', 'ftp://skip.example'], 2))
    .mockResolvedValueOnce(page(['https://a.example', 'http://b.example'], 2))
  await open('cache_hosts')
  expect(api.list).toHaveBeenLastCalledWith(2, 100, { platform: 'openai', type: 'apikey', lite: '1' })
  await button('一键全选').trigger('click')
  expect(wrapper.text()).toContain('已选 2 / 2 个域名')
  await open('gzip_hosts')
  expect(api.list).toHaveBeenCalledTimes(2)
  expect(wrapper.text()).toContain('已选 0 / 2 个域名')
  await button('一键全选').trigger('click')
  await button('清空选择').trigger('click')
  expect(button('添加选中域名').attributes('disabled')).toBeDefined()
  await wrapper.get('input[value="a.example"]').setValue(true)
  await button('添加选中域名').trigger('click')
  expect(wrapper.get<HTMLTextAreaElement>('#gzip_hosts').element.value).toBe('a.example')
  await button('一键全选').trigger('click')
  await button('重新读取').trigger('click')
  await flushPromises()
  expect(wrapper.text()).toContain('已选 0 / 1 个域名')
  expect(wrapper.get<HTMLTextAreaElement>('#cache_hosts').element.value).toBe('relay.example.com')
  expect(api.put).not.toHaveBeenCalled()
  wrapper.unmount()
})

it('keeps custom pools by default, replaces only selected hosts and deduplicates pasted rules', async () => {
  const { wrapper, open, button } = await setup(['relay.example.com=http2/2'])
  api.list.mockResolvedValueOnce(page(['https://relay.example.com', 'https://second.example.com:8080']))
  await open('transport_hosts')
  const mode = wrapper.get('select[aria-label="批量连接方式"]')
  expect(mode.findAll('option').map(option => option.element.value)).toEqual(['http1', 'http2', 'http2/2', 'http2/4'])
  await mode.setValue('http2/4')
  await button('一键全选').trigger('click')
  await button('添加选中域名').trigger('click')
  const rules = wrapper.get<HTMLTextAreaElement>('#transport_hosts')
  expect(rules.element.value).toBe('relay.example.com=http2/2\nsecond.example.com=http2/4')
  await button('一键全选').trigger('click')
  await button('添加选中域名').trigger('click')
  expect(app.showInfo).toHaveBeenCalledOnce()
  await wrapper.get('input[value="relay.example.com"]').setValue(true)
  await mode.setValue('http1')
  await wrapper.get('input[type="checkbox"]:not([value]):not([id])').setValue(false)
  await button('应用并覆盖选中域名的规则').trigger('click')
  expect(rules.element.value).toBe('relay.example.com=http1\nsecond.example.com=http2/4')
  await rules.setValue(rules.element.value + '，RELAY.EXAMPLE.COM = http2\nTHIRD.EXAMPLE = HTTP2/2')
  await rules.trigger('blur')
  expect(rules.element.value.split('\n')).toHaveLength(3)
  await wrapper.get('button.btn-primary').trigger('click')
  await flushPromises()
  expect(api.put.mock.calls[0][1].values.transport_hosts).toEqual([
    'relay.example.com=http1', 'second.example.com=http2/4', 'third.example=http2/2',
  ])
  wrapper.unmount()
})

it('requires an exact model, preserves its case and ports, and excludes HTTP from continuation', async () => {
  const { wrapper, open, button } = await setup()
  api.list.mockResolvedValueOnce(page(['https://a.example:8443/v1', 'https://a.example:443', 'http://b.example']))
  const rules = wrapper.get<HTMLTextAreaElement>('#incremental_targets')
  await rules.setValue('A.EXAMPLE:443/org/model')
  await open('incremental_targets')
  await button('一键全选').trigger('click')
  expect(button('添加选中域名').attributes('disabled')).toBeDefined()
  const model = wrapper.get('input[aria-label="准确的上游模型名"]')
  await model.setValue('org/*')
  expect(button('添加选中域名').attributes('disabled')).toBeDefined()
  await model.setValue('org/Model')
  await button('添加选中域名').trigger('click')
  expect(rules.element.value.split('\n')).toEqual(['a.example:443/org/model', 'a.example:443/org/Model', 'a.example:8443/org/Model'])
  wrapper.unmount()
})

it('refreshes real-traffic observations without losing the draft and lets automatic mode use an empty list', async () => {
  const { wrapper, button, values } = await setup()
  await wrapper.get('#cache_auto').trigger('click')
  await wrapper.get('#cache_hosts').setValue('')
  api.get.mockResolvedValueOnce({ data: { version: 2, values, pauses: [
    { feature: 'cache', account_id: 13, host: 'https://relay.test', model: 'gpt-5.4', status: 'not_rejected', observed_at: '2026-12-28T11:00:00Z', until: '2027-01-04T11:00:00Z' },
  ] } })
  await button('刷新回退记录').trigger('click')
  await flushPromises()
  expect(wrapper.text()).toContain('https://relay.test #13')
  expect(wrapper.text()).toContain('gpt-5.4')
  expect(wrapper.text()).toContain('未见明确拒绝')
  await button('保存网关设置').trigger('click')
  await flushPromises()
  expect(api.put.mock.calls[0][1]).toMatchObject({ version: 0, values: { cache_auto: true, cache_hosts: [], incremental_enabled: false } })
  wrapper.unmount()
})

it('shows real-traffic fallback records without sending upstream compatibility probes', async () => {
  const { wrapper, button } = await setup()
  expect(wrapper.text()).toContain('兼容性只依据真实用户请求被动观察')
  expect(wrapper.text()).toContain('不会自动检测上游兼容性')
  expect(wrapper.findComponent({ name: 'UpstreamCompatibility' }).exists()).toBe(true)
  expect(api.post).not.toHaveBeenCalled()
  await button('刷新回退记录').trigger('click')
  await flushPromises()
  expect(api.post).not.toHaveBeenCalled()
  expect(api.get).toHaveBeenCalledWith('/admin/settings/gateway-tuning')
  wrapper.unmount()
})

it('loads host rules without sending upstream compatibility requests', async () => {
  const { wrapper, open, button } = await setup()
  api.list.mockResolvedValueOnce({ pages: 1, items: [
    { id: 1, name: 'default', credentials: {} },
    { id: 2, name: 'custom', credentials: { base_url: 'https://a.example' } },
    { id: 3, name: 'shadow', parent_account_id: 2, credentials: { base_url: 'https://a.example' } },
  ] })
  await open('transport_hosts')
  await button('一键全选').trigger('click')
  await flushPromises()
  expect(api.list).toHaveBeenCalled()
  expect(api.post).not.toHaveBeenCalled()
  expect(wrapper.text()).toContain('不会自动检测上游兼容性')
  wrapper.unmount()
})

it('rejects over-limit batches without changing the draft', async () => {
  const { wrapper, open, button } = await setup()
  const rules = wrapper.get<HTMLTextAreaElement>('#cache_hosts')
  const original = Array.from({ length: 500 }, (_, i) => i + '.example').join('\n')
  await rules.setValue(original)
  await open('cache_hosts')
  await button('一键全选').trigger('click')
  await button('添加选中域名').trigger('click')
  expect(rules.element.value).toBe(original)
  expect(app.showError).toHaveBeenCalledOnce()
  wrapper.unmount()
})
