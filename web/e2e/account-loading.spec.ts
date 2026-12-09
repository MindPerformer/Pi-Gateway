import type {Page, Route} from '@playwright/test'
import {expect, test} from './admin.fixture'

function accountResponse(name: string) {
    return {accounts: [{
        id: 7, name, email: 'account@example.test', account_id: 'fixture-account',
        enabled: true, status: 'ready', concurrency: 3, inflight: 0,
        request_count: 37, last_used_at: Date.now(), quota: {windows: []},
    }]}
}

async function holdEndpoint(page: Page, path: string) {
    const pending: Route[] = []
    await page.route(url => url.pathname === path, route => { pending.push(route) })
    return pending
}

async function releaseResponse(page: Page, route: Route, json: unknown, status = 200) {
    const received = page.waitForResponse(response => response.request() === route.request())
    await route.fulfill({json, status})
    await (await received).finished()
    // Let completed fetch handlers and Vue's render finish before checking that
    // an older response did not overwrite newer state or show a stale toast.
    await page.evaluate(() => new Promise<void>(resolve => {
        requestAnimationFrame(() => requestAnimationFrame(() => resolve()))
    }))
}

async function fastDashboard(page: Page) {
    const now = Date.now()
    const responses: Record<string, unknown> = {
        '/api/overview': {
            accounts: {total: 2, enabled: 1, by_status: {ready: 2}, expiring_soon: []},
            keys: 1, keys_enabled: 1,
            upstream: {base_url: 'https://example.test', transport: 'websocket-cached', websocket_pool: 1, user_agent: 'fixture-agent', originator: 'fast-profile'},
            settings: {default_strategy: 'round_robin', max_concurrent_per_account: 3},
        },
        '/api/stats/summary': {
            request_count: 37, success_count: 35, failure_count: 1, cancelled_count: 1, incomplete_count: 0,
            input_tokens: 2000, output_tokens: 400, total_tokens: 2400, cached_tokens: 1000,
            cached_token_rate: 0.5, cache_hit_request_rate: 0.4, avg_latency_ms: 25,
        },
        '/api/stats/trend': {buckets: [{
            bucket_start: now - 3_600_000, request_count: 37,
            input_tokens: 2000, output_tokens: 400, total_tokens: 2400, cached_tokens: 1000,
        }]},
        '/api/usage/records': {records: [{
            id: 51, account_name: 'Fast ledger account', model: 'fast-model', outcome: 'succeeded',
            started_at: now, total_tokens: 70, latency_ms: 25, cost_usd: 0.001,
        }], total: 1},
    }
    await page.route(url => Object.hasOwn(responses, url.pathname), route => {
        return route.fulfill({json: responses[new URL(route.request().url()).pathname]})
    })
}

async function expectFastDashboard(page: Page) {
    await expect(page.locator('.identity-primary strong')).toHaveText('fast-profile')
    await expect(page.locator('.metric-value').nth(1)).toHaveText('37')
    await expect(page.locator('.usage-card tbody')).toContainText('fast-model')
    await expect(page.locator('.dashboard-content')).toHaveAttribute('aria-busy', 'false')
}

test('dashboard displays fast sections while accounts is pending and ignores an older refresh', async ({page, admin}) => {
    await fastDashboard(page)
    const pending = await holdEndpoint(page, '/api/accounts')
    await page.goto('/dashboard')
    await expect.poll(() => pending.length).toBe(1)
    await expectFastDashboard(page)
    await expect(page.locator('.account-overview-card')).toHaveCount(0)

    await page.locator('.dashboard-view .refresh-button').click()
    await expect.poll(() => pending.length).toBe(2)
    await expectFastDashboard(page)
    await releaseResponse(page, pending[1]!, accountResponse('Latest account'))
    await expect(page.locator('.account-overview-card')).toContainText('Latest account')

    await releaseResponse(page, pending[0]!, accountResponse('Obsolete account'))
    await expect(page.locator('.account-overview-card')).toContainText('Latest account')
    await expect(page.locator('.account-overview-card')).not.toContainText('Obsolete account')
    expect(admin.unexpected).toEqual([])
})

test('captures displays its main list before the account filter is available', async ({page, admin}) => {
    const pending = await holdEndpoint(page, '/api/accounts')
    await page.goto('/captures')
    await expect.poll(() => pending.length).toBe(1)
    await expect(page.getByRole('link', {name: '#101', exact: true})).toBeVisible()
    expect(admin.requests.filter(request => request.path === '/api/captures')).toHaveLength(1)
    await expect(page.locator('#f-account option[value="7"]')).toHaveCount(0)

    await releaseResponse(page, pending[0]!, accountResponse('Loaded account'))
    await expect(page.locator('#f-account option[value="7"]')).toHaveText('Loaded account')
    expect(admin.requests.filter(request => request.path === '/api/captures')).toHaveLength(1)
})

test('captures ignores a previous list response after filters change', async ({page, admin}) => {
    const pending = await holdEndpoint(page, '/api/captures')
    await page.goto('/captures')
    await expect.poll(() => pending.length).toBe(1)
    await page.locator('#f-outcome').selectOption('ok')
    await expect.poll(() => pending.length).toBe(2)
    expect(new URL(pending[1]!.request().url()).searchParams.get('outcome')).toBe('ok')

    const current = {...admin.captures[0]!, id: 202, model: 'current-filter-model'}
    await releaseResponse(page, pending[1]!, {captures: [current], total: 1})
    await expect(page.getByRole('link', {name: '#202', exact: true})).toBeVisible()
    await releaseResponse(page, pending[0]!, {captures: admin.captures, total: admin.captures.length})
    await expect(page.getByRole('link', {name: '#202', exact: true})).toBeVisible()
    await expect(page.getByRole('link', {name: '#101', exact: true})).toHaveCount(0)
})

test('leaving captures prevents late requests from changing the new page or showing errors', async ({page, admin}) => {
    await fastDashboard(page)
    const accounts = await holdEndpoint(page, '/api/accounts')
    const captures = await holdEndpoint(page, '/api/captures')
    await page.goto('/captures')
    await expect.poll(() => accounts.length).toBe(1)
    await expect.poll(() => captures.length).toBe(1)

    await page.locator('.sidebar-nav a[href="/dashboard"]').click()
    await expect.poll(() => accounts.length).toBe(2)
    await expectFastDashboard(page)
    await releaseResponse(page, captures[0]!, {error: 'obsolete capture failure'}, 500)
    await releaseResponse(page, accounts[0]!, accountResponse('Old page account'))
    await expect(page.getByText('obsolete capture failure', {exact: true})).toHaveCount(0)
    expect(captures).toHaveLength(1)

    await releaseResponse(page, accounts[1]!, accountResponse('Current page account'))
    await expect(page.locator('.account-overview-card')).toContainText('Current page account')
    await expect(page.locator('.account-overview-card')).not.toContainText('Old page account')
    expect(admin.unexpected).toEqual([])
})
