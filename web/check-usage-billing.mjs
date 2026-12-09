import {loadTestModule} from './test-module-loader.mjs'
import assert from 'node:assert/strict'
import {fileURLToPath} from 'node:url'
import {build} from 'esbuild'
import * as vue from 'vue'
import {renderToString} from '@vue/server-renderer'


const bundle = await build({
    entryPoints: [fileURLToPath(new URL('./src/i18n/messages.ts', import.meta.url))],
    bundle: true,
    write: false,
    platform: 'node',
    format: 'esm',
    logLevel: 'silent'
})
const messages = await import(`data:text/javascript;base64,${Buffer.from(bundle.outputFiles[0].text).toString('base64')}`)
async function checkLocale(locale) {
    const t = (key, params) => messages.translate(locale, key, params)
    const i18n = {currentLocale: () => locale, formatDateTime: String, useI18n: () => ({t, locale: vue.ref(locale)})}
    const money = await loadTestModule('./src/api/stats-format.ts', {'../i18n': i18n})

    const badges = (await loadTestModule('./src/components/usage/UsageRequestBadges.vue', {vue, '../../i18n': i18n})).default
    const billing = (await loadTestModule('./src/components/usage/UsageBillingDetails.vue', {vue, '../../i18n': i18n, '../../api/stats-format': money})).default
    const render = (component, record) => renderToString(vue.createSSRApp({render: () => vue.h(component, {record})}))
    const row = {
        reasoning_effort: 'xhigh', requested_service_tier: 'priority', service_tier: 'priority', cost_usd: 2.1,
        billing_details: {
            version: 'model-pricing-v2', tier: 'fast', tier_source: 'upstream', price_source: 'builtin',
            long_context: true, context_threshold: 272000,
            base_rates: {input: 2, cached_input: 0.2, cache_write: 2.5, output: 10},
            context_rates: {input: 4, cached_input: 0.4, cache_write: 5, output: 15},
            effective_rates: {input: 8, cached_input: 0.8, cache_write: 10, output: 30},
            context_multipliers: {input: 2, cached_input: 2, cache_write: 2, output: 1.5},
            tier_multipliers: {input: 2, cached_input: 2, cache_write: 2, output: 2},
            base_cost_micros: 600000, context_cost_micros: 1050000, total_cost_micros: 2100000,
        },
    }
    await Promise.all(['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'].map(async (effort, index) => {
        const html = await render(badges, {...row, reasoning_effort: effort})
        assert.ok(html.includes(`reasoning-level-${index}`), html)
        assert.ok(html.includes('fast-badge'))
    }))
    await Promise.all(['', 'default', 'standard', 'flex', 'auto'].map(async tier => {
        assert.ok(!(await render(badges, {...row, service_tier: tier})).includes('fast-badge'), tier)
    }))
    const html = await render(billing, row)
    for (const key of ['usage.originalCost', 'usage.contextMultipliers', 'usage.fastRates', 'usage.totalCost']) assert.ok(html.includes(t(key)))
    for (const cost of [0.6, 1.05, 2.1]) assert.ok(html.includes(money.money(cost)))
    assert.ok(html.includes('×1.5'))
    assert.ok(html.includes('priority'))
    const exact = await render(billing, {...row, billing_details: {
        ...row.billing_details, catalog_version: 42, source_id: 'fixture-source', source_url: 'https://example.test/prices.json', model: 'billing-alias', context_comparison: 'gt',
        base_decimal_rates: {input: '0.123456789', cached_input: '', cache_write: '0', output: '10'},
        context_decimal_rates: {input: '0.246913578', cached_input: '', cache_write: '0', output: '20'},
        effective_decimal_rates: {input: '0.493827156', cached_input: '', cache_write: '0', output: '40'},
    }})
    assert.ok(exact.includes('$0.123456789 / — / $0 / $10'))
    assert.ok(exact.includes('$0.493827156 / — / $0 / $40'))
    assert.ok(exact.includes('fixture-source') && exact.includes('billing-alias') && exact.includes('https://example.test/prices.json'))
    assert.ok(exact.includes('42 / model-pricing-v2') && exact.includes('&gt;'))
    const historical = await render(billing, {...row, billing_details: null})
    assert.ok(historical.includes(t('usage.historicalBilling')))
    assert.ok(!historical.includes('×2'))
    const unconfirmed = await render(billing, {
        ...row,
        service_tier: '',
        billing_details: {...row.billing_details, tier_source: 'default'}
    })
    assert.ok(unconfirmed.includes(t('usage.tierFallbackHint')))

    await checkHttpStatusPresentation(i18n, t)
}

async function createStatusRenderers(i18n) {
    const status = await loadTestModule('./src/utils/httpStatus.ts', {})
    const badge = await loadTestModule('./src/components/Badge.vue', {vue})
    const empty = {inheritAttrs: false, render: () => null}
    const captureRow = (await loadTestModule('./src/components/CaptureRow.vue', {
        vue, 'vue-router': {RouterLink: empty}, './Badge.vue': badge, '../i18n': i18n,
        '../stores/ui': {formatBytes: String, formatDuration: String, formatRelative: String},
        '../utils/httpStatus': status,
    })).default
    const usageTable = (await loadTestModule('./src/components/usage/UsageRecordsTable.vue', {
        vue, 'lucide-vue-next': {ArrowRight: empty, Eye: empty, FileText: empty, Info: empty},
        '../../i18n': i18n, '../../utils/httpStatus': status,
        './UsageTokenCell.vue': {default: empty}, './UsageLatencyCell.vue': {default: empty},
        './UsageCostCell.vue': {default: empty}, './UsageRequestBadges.vue': {default: empty},
    })).default
    const captureHTML = (code, outcome = 'ok') => renderToString(vue.createSSRApp({render: () => vue.h(captureRow, {
        capture: {id: 1, created_at: 1, duration_ms: 1, request_bytes: 1, total_tokens: 0,
            client_transport: 'ws', upstream_transport: 'ws', status: code, outcome},
    })})).then(html => html.replace(/<!--.*?-->/gs, ''))
    const usageHTML = (code, outcome = 'succeeded') => renderToString(vue.createSSRApp({render: () => vue.h(usageTable, {
        rows: [{id: 1, started_at: 1, client_transport: 'ws', upstream_transport: 'ws', status_code: code, outcome,
            error_code: outcome === 'failed' ? 'upstream_error' : ''}],
    })}))
    return {captureHTML, usageHTML}
}

function assertUpgradeAccessibility(html, code, t) {
    if (code === 101) {
        assert.ok(html.includes(`title="${t('common.httpUpgradeSucceeded')}"`))
        assert.match(html, new RegExp(`class="sr-only"[^>]*> — ${t('common.httpUpgradeSucceeded')}<`))
        return
    }
    assert.ok(!html.includes(t('common.httpUpgradeSucceeded')))
}

async function checkStatusCodes({captureHTML, usageHTML}, t) {
    for (const [code, captureTone, usageTone] of [
        [0, 'neutral', 'neutral'], [100, 'neutral', 'danger'], [101, 'success', 'success'],
        [102, 'neutral', 'danger'], [103, 'neutral', 'danger'], [199, 'neutral', 'danger'],
        [200, 'success', 'success'], [204, 'success', 'success'], [299, 'success', 'success'],
        [301, 'neutral', 'warn'], [400, 'danger', 'danger'], [499, 'danger', 'danger'], [500, 'danger', 'danger'],
    ]) {
        const capture = await captureHTML(code)
        const usage = await usageHTML(code)
        assert.match(capture, new RegExp(`class="badge badge-${captureTone}"[^>]*>\\s*${code || '—'}(?:<|\\s)`))
        assert.match(usage, new RegExp(`class="status-code status-${usageTone}"[^>]*>\\s*${code || '—'}(?:<|\\s)`))
        assertUpgradeAccessibility(capture, code, t)
        assertUpgradeAccessibility(usage, code, t)
    }
}

async function checkRequestOutcomes({captureHTML, usageHTML}, t) {
    for (const [captureOutcome, usageOutcome, tone] of [
        ['ok', 'succeeded', 'success'], ['aborted', 'cancelled', 'warn'], ['error', 'failed', 'danger'],
    ]) {
        const capture = await captureHTML(101, captureOutcome)
        const usage = await usageHTML(101, usageOutcome)
        assert.match(capture, new RegExp(`class="badge badge-${tone}"[^>]*>${captureOutcome}<`))
        assert.match(usage, new RegExp(`class="outcome-label outcome-${usageOutcome}"[^>]*>${t(`usage.outcome.${usageOutcome}`)}<`))
        if (usageOutcome === 'failed') assert.ok(usage.includes('upstream_error'))
    }
}

async function checkHttpStatusPresentation(i18n, t) {
    const renderers = await createStatusRenderers(i18n)
    await checkStatusCodes(renderers, t)
    await checkRequestOutcomes(renderers, t)
}

// Each language owns its translation closure and loaded components; concurrent SSR never mutates a shared locale.
await Promise.all(['en', 'zh-CN'].map(checkLocale))
console.log('PASS: reasoning badge level colors, actual Fast-only badges, stored billing rates/costs, unconfirmed tiers and historical records in both languages')
console.log('PASS: HTTP 101 upgrade status, accessible labels, unchanged non-upgrade colors and independent request outcomes in both languages')
