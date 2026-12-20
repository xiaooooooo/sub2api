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
    overload_seconds: 1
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
  return { wrapper, values, open, button }
}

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

it('runs probes only on request, keeps existing pool rules and stages verified targets until save', async () => {
  const { wrapper, button } = await setup(['relay.example.com=http2/2'])
  api.list.mockResolvedValueOnce(page(['https://relay.example.com', 'https://next.example:8443', 'http://skip.example']))
  const details = wrapper.get('details')
  details.element.open = true
  await details.trigger('toggle')
  await button('读取检测账号').trigger('click')
  await flushPromises()
  const model = wrapper.get('input[aria-label="准确的上游模型名"]')
  await model.setValue('Org/Test')
  expect(api.post).not.toHaveBeenCalled()
  const good = { host: 'relay.example.com', baseline: 'ok', protocol: 'http2', continuation: 'ok', gzip: 'ok' }
  api.post.mockResolvedValueOnce({ data: good }).mockResolvedValueOnce({
    data: { ...good, host: 'next.example:8443', continuation: 'mismatch', gzip: 'http_415' },
  })
  await button('检测全部 2 个账号（最多 6 次请求）').trigger('click')
  await flushPromises()
  expect(api.post).toHaveBeenCalledTimes(2)
  expect(api.post).toHaveBeenCalledWith('/admin/accounts/1/upstream-compatibility', { model: 'Org/Test' }, expect.anything())
  expect(wrapper.text()).toContain('口令不符')
  expect(wrapper.text()).toContain('HTTP 415')
  await button('将 3 条建议填入草稿').trigger('click')
  expect(api.put).not.toHaveBeenCalled()
  await model.setValue('Other')
  expect(wrapper.text()).not.toContain('口令不符')
  await wrapper.get('#h2_fallback').trigger('click')
  await button('保存网关设置').trigger('click')
  await flushPromises()
  expect(api.put.mock.calls[0][1].values).toMatchObject({
    transport_hosts: ['relay.example.com=http2/2', 'next.example=http2'], gzip_hosts: [],
    incremental_targets: ['relay.example.com/Org/Test'], incremental_enabled: false, h2_fallback: false,
  })
  wrapper.unmount()
})

it('withholds shared rules when a second account has failed the probe', async () => {
  const { wrapper, button } = await setup()
  api.list.mockResolvedValueOnce(page(['https://a.example', 'https://a.example']))
  const details = wrapper.get('details')
  details.element.open = true
  await details.trigger('toggle')
  await button('读取检测账号').trigger('click')
  await flushPromises()
  await wrapper.get('#gzip_mode').setValue('list')
  await wrapper.get('input[aria-label="准确的上游模型名"]').setValue('Test')
  const good = { host: 'a.example', baseline: 'ok', protocol: 'http2', continuation: 'ok', gzip: 'ok' }
  api.post.mockResolvedValueOnce({ data: good }).mockRejectedValueOnce(new Error('Timeout'))
  await button('检测全部 2 个账号（最多 6 次请求）').trigger('click')
  await flushPromises()
  expect(button('将 0 条建议填入草稿').attributes('disabled')).toBeDefined()
  api.post.mockResolvedValueOnce({ data: good })
  await wrapper.findAll('tbody button')[1].trigger('click')
  await flushPromises()
  await button('将 3 条建议填入草稿').trigger('click')
  expect(wrapper.get<HTMLTextAreaElement>('#gzip_hosts').element.value).toBe('a.example')
  expect(api.put).not.toHaveBeenCalled()
  wrapper.unmount()
})

it('discards stale passes and late responses when stopping a new batch', async () => {
  const { wrapper, button } = await setup()
  api.list.mockResolvedValueOnce({ pages: 1, items: [
    { id: 1, name: 'default', credentials: {} },
    { id: 2, name: 'custom', credentials: { base_url: 'https://a.example' } },
    { id: 3, name: 'shadow', parent_account_id: 2, credentials: { base_url: 'https://a.example' } },
  ] })
  const details = wrapper.get('details')
  details.element.open = true
  await details.trigger('toggle')
  await button('读取检测账号').trigger('click')
  await flushPromises()
  expect(wrapper.findAll('tbody tr')).toHaveLength(2)
  expect(wrapper.text()).toContain('api.openai.com')
  await wrapper.get('input[aria-label="准确的上游模型名"]').setValue('Test')
  const good = { host: 'api.openai.com', baseline: 'ok', protocol: 'http2', continuation: 'ok', gzip: 'ok' }
  api.post.mockResolvedValueOnce({ data: good }).mockResolvedValueOnce({ data: { ...good, host: 'a.example' } })
  const all = '检测全部 2 个账号（最多 6 次请求）'
  await button(all).trigger('click')
  await flushPromises()
  expect(wrapper.text()).toContain('将 4 条建议填入草稿')
  api.post.mockImplementationOnce((_path, _body, { signal }) => new Promise(resolve => {
    signal.addEventListener('abort', () => resolve({ data: good }))
  }))
  await button(all).trigger('click')
  await button('停止检测').trigger('click')
  await flushPromises()
  expect(api.post).toHaveBeenCalledTimes(3)
  expect(wrapper.get('tbody').text()).not.toContain('通过')
  expect(wrapper.text()).not.toContain('条建议填入草稿')
  expect(button(all).attributes('disabled')).toBeUndefined()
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
