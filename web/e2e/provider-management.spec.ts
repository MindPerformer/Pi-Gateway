import {readFileSync} from 'node:fs'
import {expect, test, type Page} from '@playwright/test'
import type {Rule} from '../src/api/rules'
import type {GeminiSettings, RuleProvider} from '../src/api/providers'

const models = ['fixture-gemini-model', 'fixture-gemini-lite']
const config: GeminiSettings = {configured: true, clientId: 'test-client.apps.example', clientSecretConfigured: true, appName: 'Fixture gateway', appVersion: '1', models}
const chat = {id: 11, name: 'Legacy ChatGPT', enabled: true, status: 'ready', group_ids: [], disabled_models: [], codex_linked: true, quota: {windows: []}}
const google = {id: 21, name: 'Test Ultra', provider: 'gemini', authMode: 'ai_ultra', enabled: true, status: 'ready', group_ids: [], disabled_models: [], proxy_id: null}
const current = {upstream_transport: 'sse', codex_client_version: 'auto', model_mappings: {}, capture_limit: 100,
    capture_enabled: false, default_model: 'test-model', default_strategy: 'smart', user_agent: 'fixture/1',
    max_concurrent_per_account: 3, refresh_margin_seconds: 60, reasoning_default_effort: 'medium',
    reasoning_default_summary: 'auto', default_proxy_url: ''}
const settings = {current, defaults: current, transports: ['sse'], strategies: ['smart'], static: {}, compaction_models: []}
type Call = {path: string; scope: string | null; method: string; body?: any}
async function setup(page: Page, options: {ready?: boolean; holdChatGPT?: Promise<void>} = {}) {
    const calls: Call[] = [], errors: string[] = []
    let oauthConfig = {...config, configured: options.ready !== false}
    let googleAccounts = options.ready === false ? [] : [{...google}]
    const catalogs = JSON.parse(readFileSync(process.env.RULES_E2E_SCOPES!, 'utf8'))
    const legacy = JSON.parse(readFileSync(process.env.RULES_E2E_CATALOG!, 'utf8'))
    const record = (r: Rule, name: string, i: number) => ({...r, id: 'overlapping-id', revision: i, name, description: '', enabled: true, order_index: 0})
    const rules: Record<RuleProvider, Rule[]> = {
        chatgpt: [record(legacy.examples[0], 'Original ChatGPT rule', 2)],
        common: [record(catalogs.common.examples[0], 'Shared ingress rule', 13)],
        gemini: [record(catalogs.gemini.examples[0], 'Native Gemini limit', 41)],
    }
    const versions = {chatgpt: 2, common: 13, gemini: 41}
    await page.addInitScript(() => {localStorage.setItem('pi-gateway-token', 'local-admin-fixture'); localStorage.setItem('pi-gateway-locale', 'zh-CN')})
    page.on('pageerror', e => errors.push(e.message))
    await page.route(url => url.pathname.startsWith('/v1/'), route => { errors.push('unexpected inference'); return route.abort() })
    await page.route(url => url.pathname.startsWith('/api/'), async route => {
        const req = route.request(), url = new URL(req.url()), path = url.pathname, scope = url.searchParams.get('provider'), method = req.method()
        const body = req.postData() ? req.postDataJSON() : undefined
        calls.push({path, scope, method, body})
        const respond = (json: unknown, status = 200) => route.fulfill({status, json})
        if (path === '/api/auth/me') return respond({username: 'fixture'})
        if (path === '/api/settings') return respond(settings)
        if (path === '/api/account-groups') return respond({groups: []})
        if (path === '/api/proxies') return respond({items: [], total: 0})
        if (path === '/api/accounts') {
            if (scope === 'chatgpt' && options.holdChatGPT) await options.holdChatGPT
            if (scope === 'gemini') return respond({accounts: googleAccounts})
            if (scope === 'all') return respond({accounts: [chat, ...googleAccounts]})
            if (scope === 'chatgpt') return respond({accounts: [chat]})
        }
        if (path === '/api/providers/gemini/settings') {
            if (method === 'PUT') {
                oauthConfig = {...oauthConfig, clientId: body.clientId, appName: body.appName, appVersion: body.appVersion,
                    configured: !!body.clientId && !!body.appName && !!body.appVersion,
                    clientSecretConfigured: body.clientSecret === undefined ? oauthConfig.clientSecretConfigured : !!body.clientSecret}
            }
            return respond(oauthConfig)
        }
        if (path === '/api/providers/gemini/oauth/start') return respond({flowId: 'test-flow', authUrl: 'https://accounts.google.com/o/oauth2/v2/auth?state=synthetic', redirectUri: 'http://localhost:41807/oauth2callback', expiresAt: '2099-01-01T00:00:00Z'})
        if (path === '/api/providers/gemini/oauth/test-flow/complete') { googleAccounts = [{...google}]; return respond({account: google}) }
        if (path === '/api/providers/gemini/accounts/21' && method === 'PATCH') { googleAccounts = googleAccounts.map(a => ({...a, ...body})); return respond({account: googleAccounts[0]}) }
        if (path.startsWith('/api/rules') && scope && Object.hasOwn(rules, scope)) {
            const key = scope as RuleProvider
            if (path === '/api/rules/schema') return respond(key === 'chatgpt' ? legacy : catalogs[key])
            if (path === '/api/rules/validate') return respond({valid: true, rule: body.rule})
            if (path === '/api/rules/simulate') return respond({valid: true, result: {body: body.input.body, model: 'offline-preview'}})
            if (path === '/api/rules' && method === 'GET') return respond({rules: rules[key], total: rules[key].length, page: 1, page_size: 20, version: versions[key]})
            if (path.endsWith('/overlapping-id') && method === 'PUT') {
                if (body.expected_revision !== rules[key][0]?.revision) return respond({error: 'wrong scope revision'}, 409)
                rules[key] = [{...body.rule, revision: ++versions[key]}]
                return respond({rule: rules[key][0], version: versions[key]})
            }
        }
        errors.push(`${method} ${path}${url.search}`)
        return respond({error: 'unexpected admin request'}, 501)
    })
    return {calls, errors, rules}
}

test('账号按类型展示，Gemini 编辑和重新授权不会触发 ChatGPT 或 Codex', async ({page}) => {
    const state = await setup(page)
    await page.goto('/accounts')
    await expect(page.getByRole('tab', {name: 'ChatGPT'})).toHaveAttribute('aria-selected','true')
    await expect(page.getByText(chat.name, {exact: true})).toBeVisible()
    await page.getByRole('tab', {name: 'ChatGPT'}).press('ArrowRight')
    await expect(page.getByRole('tab', {name: 'Gemini'})).toBeFocused()
    await expect(page.getByText(google.name, {exact: true})).toBeVisible()
    await expect(page.getByText(chat.name, {exact: true})).toHaveCount(0)
    await expect(page.getByRole('button', {name: /Codex/})).toHaveCount(0)
    await expect(page.getByText(models[0]!, {exact: true})).toBeVisible()
    await page.getByRole('button', {name: '编辑', exact: true}).click()
    await page.getByRole('dialog').getByLabel(models[1]!, {exact: true}).check()
    await page.getByRole('dialog').getByRole('button', {name: '保存', exact: true}).click()
    await expect.poll(() => state.calls.find(c => c.method === 'PATCH')?.body.disabledModels).toEqual([models[1]])
    await page.getByRole('button', {name: '重新授权 Google 账号'}).click()
    await expect(page.getByRole('dialog').getByRole('radio')).toHaveCount(0)
    await page.getByRole('button', {name: '开始 Google 授权'}).click()
    await expect.poll(() => state.calls.find(c => c.path.endsWith('/oauth/start'))?.body).toEqual({accountId: google.id})
    await expect(page.getByRole('link', {name: '打开 Google 授权页'})).toHaveAttribute('href', /accounts\.google\.com/)
    expect(state.calls.some(c => c.path.startsWith('/api/oauth/'))).toBe(false)
    expect(state.errors).toEqual([])
})

test('新增向导从 ChatGPT 切换到 Gemini，未配置时给出设置入口，保存后使用独立 Google 回调', async ({page}) => {
    const state = await setup(page, {ready: false})
    await page.setViewportSize({width: 390, height: 850})
    await page.goto('/accounts')
    await page.getByRole('button', {name: '添加账号', exact: true}).click()
    const modal = page.getByRole('dialog')
    await expect(modal.getByRole('radio', {name: 'ChatGPT'})).toBeChecked()
    await modal.getByRole('radio', {name: 'Gemini'}).check()
    await expect(modal.getByRole('button', {name: '开始 Google 授权'})).toBeDisabled()
    await expect(modal.getByRole('link', {name: '查看非付费服务条款'})).toHaveAttribute('href', /ai\.google\.dev/)
    await modal.getByRole('link', {name: '配置 Google OAuth'}).click()
    await expect(page).toHaveURL(/\/settings#gemini-provider$/)
    const panel = page.locator('#gemini-provider')
    await panel.getByLabel('Google OAuth Client ID', {exact: true}).fill('operator-client.apps.example')
    await panel.getByLabel('获准的应用名称').fill('OwnGateway')
    await panel.getByLabel('应用版本').fill('1.2.1')
    await panel.getByRole('button', {name: '保存 Gemini 设置'}).click()
    await expect(panel.getByText('已配置 Google OAuth。', {exact: true})).toBeVisible()
    const put = state.calls.find(c => c.method === 'PUT')!
    expect(put.body).toEqual({clientId: 'operator-client.apps.example', appName: 'OwnGateway', appVersion: '1.2.1'})
    await page.goto('/accounts')
    await page.getByRole('tab', {name: 'Gemini'}).click()
    await expect(page.getByText('暂无 Gemini 账号。可通过 Google OAuth 添加。')).toBeVisible()
    await page.getByRole('button', {name: '添加账号', exact: true}).click()
    await expect(modal.getByRole('radio', {name: 'Gemini'})).toBeChecked()
    await modal.getByRole('button', {name: '开始 Google 授权'}).click()
    await expect(modal.getByRole('radio', {name: 'ChatGPT'})).toBeDisabled()
    const callback = 'http://localhost:41807/oauth2callback?code=test-only&state=synthetic'
    await modal.getByLabel('Google 完整回调地址').fill(callback)
    await modal.getByRole('button', {name: '完成关联'}).click()
    await expect(page.getByText(google.name, {exact: true})).toBeVisible()
    expect(state.calls.find(c => c.path.endsWith('/test-flow/complete'))?.body).toEqual({redirectUrl: callback})
    expect(state.calls.some(c => c.path.startsWith('/api/oauth/'))).toBe(false)
    expect(state.errors).toEqual([])
})

test('慢返回的 ChatGPT 列表不覆盖已选 Gemini', async ({page}) => {
    let unblock = () => {}
    const hold = new Promise<void>(resolve => {unblock = resolve})
    const state = await setup(page, {holdChatGPT: hold})
    await page.goto('/accounts', {waitUntil: 'domcontentloaded'})
    await expect.poll(() => state.calls.some(c => c.path === '/api/accounts' && c.scope === 'chatgpt')).toBe(true)
    await page.getByRole('tab', {name: 'Gemini'}).click()
    await expect(page.getByText(google.name, {exact: true})).toBeVisible()
    const stale = page.waitForResponse(resp => new URL(resp.url()).pathname === '/api/accounts' && resp.url().includes('provider=chatgpt'))
    unblock(); await stale
    await expect(page.getByText(google.name, {exact: true})).toBeVisible()
    await expect(page.getByText(chat.name, {exact: true})).toHaveCount(0)
    expect(state.errors).toEqual([])
})

test('规则独立使用真实作用域 schema，编辑、试运行和 CAS 不会写入同 ID 的其他分区', async ({page}) => {
    const state = await setup(page)
    await page.goto('/rules')
    await expect(page.getByRole('heading', {name: 'Original ChatGPT rule'})).toBeVisible()
    await page.getByRole('tab', {name: 'Gemini'}).click()
    await expect(page.getByRole('heading', {name: 'Native Gemini limit'})).toBeVisible()
    await page.locator('article').getByRole('button', {name: '编辑', exact: true}).click()
    const editor = page.locator('form.rule-editor')
    await expect(editor.getByTestId('rule-pipeline').locator('li')).toHaveCount(2)
    await editor.getByText('用示例 JSON 试运行规则', {exact: true}).click()
    await editor.getByRole('button', {name: '试运行草稿'}).click()
    await expect(editor.getByTestId('provider-preview-result')).toContainText('offline-preview')
    await editor.getByRole('button', {name: '保存规则', exact: true}).click()
    await expect.poll(() => state.calls.find(c => c.path === '/api/rules/overlapping-id' && c.method === 'PUT')?.scope).toBe('gemini')
    expect(state.calls.find(c => c.path.endsWith('/simulate'))?.scope).toBe('gemini')
    expect(state.calls.find(c => c.path.endsWith('/validate'))?.scope).toBe('gemini')
    expect(state.rules.common[0]!.revision).toBe(13)
    expect(state.rules.chatgpt[0]!.revision).toBe(2)
    await page.getByRole('tab', {name: '公共'}).click()
    await expect(page.getByRole('heading', {name: 'Shared ingress rule'})).toBeVisible()
    await page.getByRole('button', {name: '新增规则'}).click()
    await expect(editor.getByTestId('rule-pipeline').locator('li')).toHaveCount(1)
    await expect(editor.getByTestId('rule-pipeline')).not.toContainText('response_event')
    page.once('dialog', d => d.dismiss())
    await page.getByRole('tab', {name: 'ChatGPT'}).click()
    await expect(page.getByRole('tab', {name: '公共'})).toHaveAttribute('aria-selected', 'true')
    page.once('dialog', d => d.accept())
    await page.getByRole('tab', {name: 'ChatGPT'}).click()
    await expect(page.getByRole('heading', {name: 'Original ChatGPT rule'})).toBeVisible()
    expect(state.calls.every(c => !c.path.startsWith('/api/rules') || c.scope !== null)).toBe(true)
    expect(state.errors).toEqual([])
})
