import {loadTestModule} from './test-module-loader.mjs'
import assert from 'node:assert/strict'
import * as vue from 'vue'
import {renderToString} from '@vue/server-renderer'
import {build} from 'esbuild'
import {fileURLToPath} from 'node:url'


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
    const i18n = {
        translateNow: t,
        currentLocale: () => locale,
        useI18n: () => ({t}),
        formatDateTime: value => `time:${value}`
    }
    const ui = await loadTestModule('./src/stores/ui.ts', {
        pinia: {
            defineStore: () => {
            }
        }, vue, '../i18n': i18n
    })
    const money = await loadTestModule('./src/api/stats-format.ts', {'../i18n': i18n})
    const preference = await loadTestModule('./src/stores/quota-cost.ts', {vue})
    const {basis, setBasis} = preference.useQuotaCostBasis()
    const component = (await loadTestModule('./src/components/QuotaCostSummary.vue', {vue, '../api/stats-format': money, '../i18n': i18n, '../stores/ui': ui, '../stores/quota-cost': preference})).default
    const render = props => renderToString(vue.createSSRApp({render: () => vue.h(component, props)}))
    const usage = {cost_micros: 10000000, base_cost_micros: 4000000, priced_requests: 2, unpriced_requests: 0}
    const windowCost = {
        limit_id: 'codex',
        role: 'secondary',
        start_at: 1,
        as_of: 200,
        usage,
        estimated_total_usd: 40,
        estimated_remaining_usd: 30,
        estimated_base_total_usd: 16,
        estimated_base_remaining_usd: 12,
        estimate_source: 'current'
    }

    assert.equal(ui.formatUntil(3 * 86400000 + 7 * 3600000), '3d 7h')
    assert.equal(ui.formatUntil(2 * 86400000), '2d 0h')
    assert.equal(ui.formatUntil(86400000), '1d 0h')
    assert.equal(ui.formatUntil(3600000 + 2 * 60000), '1h 2m')
    assert.equal(ui.formatUntil(1), '1m')
    assert.equal(ui.formatUntil(0), t('common.expired'))
    assert.equal(ui.formatUntil(-1), t('common.expired'))
    assert.equal(ui.formatUntil(Number.NaN), '—')
    const html = await render({usage, windowCost})
    for (const amount of [10, 40, 30]) assert.ok(html.includes(money.money(amount)), html)
    for (const key of ['quota.windowCost', 'quota.estimatedTotal', 'quota.estimatedRemaining', 'quota.windowCostHint', 'quota.costEstimateHint']) assert.ok(html.includes(t(key)), key)
    assert.ok(html.includes('time:200'))
    const partial = {...usage, unpriced_requests: 2}
    const partialHTML = await render({
        usage: partial,
        windowCost: {...windowCost, usage: partial},
        compact: true,
        cycleLabel: '7d'
    })
    const visibleText = textContent(partialHTML)
    for (const key of ['quota.cycleUsedShort', 'quota.estimateShort']) assert.ok(visibleText.includes(t(key)))
    assert.ok(visibleText.includes(money.money(10)))
    assert.ok(visibleText.includes(money.money(40)))
    assert.ok(!visibleText.includes(t('quota.unpricedRequests', {count: 2})))
    assert.ok(!visibleText.includes(t('quota.costEstimateHint')))
    assert.ok(!partialHTML.includes(t('quota.unpricedRequests', {count: 2})))
    assert.ok(!partialHTML.includes((locale === 'zh-CN' ? '部分估算' : 'Partial estimate')))
    assert.ok(partialHTML.includes('cost-used') && partialHTML.includes('cost-estimate'))
    for (const [estimate_method, estimate_source] of [
        ['clean_prefix', 'history'],
        ['clean_delta', 'current']
    ]) {
        const recovered = await render({usage: partial, windowCost: {
            ...windowCost, usage: partial, estimate_method, estimate_source, previous_at: 100
        }})
        const amount = recovered.match(/<span class="cost-estimate">([^<]*)<strong>([^<]*)<\/strong>/)
        assert.equal(amount?.[1].trim(), t('quota.estimateShort'))
        assert.equal(amount?.[2], money.money(40))
        assert.ok(!recovered.includes(t('quota.unpricedRequests', {count: 2})))
    }
    const observedUsage = {...usage, cost_micros: 504521030, unpriced_requests: 1}
    const observedHTML = await render({usage: observedUsage, windowCost: {
        ...windowCost, usage: observedUsage, partial: true, estimate_source: 'current', estimate_method: 'observed_ratio',
        estimated_total_usd: 2102.170958333333, estimated_remaining_usd: 1597.649928333333
    }})
    assert.ok(textContent(observedHTML).includes(money.money(2102.17)), observedHTML)
    assert.ok(observedHTML.includes(t('quota.costObservedRatioHint')))
    assert.ok(!observedHTML.includes(t('quota.unpricedRequests', {count: 1})))
    assert.ok(!observedHTML.includes('≥'))
    const minCost = {...windowCost, usage: partial, unavailable_reason: 'unpriced', estimated_total_usd: null, estimated_remaining_usd: null,
        estimated_base_total_usd: null, estimated_base_remaining_usd: null,
        estimate_minimum: {total_usd: 135.129, remaining_usd: 119.029, base_total_usd: 100.019, base_remaining_usd: 88.009}}
    const minHtml = await render({usage: partial, windowCost: minCost})
    assert.ok(textContent(minHtml).includes(money.money(135.13)), minHtml)
    assert.ok(minHtml.includes(money.money(119.029)))
    assert.ok(minHtml.includes(t('quota.costConservativeEstimateHint')))
    assert.ok(!minHtml.includes('≥'))
    assert.ok(!minHtml.includes(t('quota.costUnpriced')))
    assert.ok(!minHtml.includes(t('quota.unpricedRequests', {count: 2})))
    setBasis('base')
    const minBase = await render({usage: partial, windowCost: minCost})
    assert.ok(textContent(minBase).includes(money.money(100.02)), minBase)
    setBasis('api')
    const unavailableWithFailures = await render({usage: partial, windowCost: {
        ...windowCost, usage: partial, unavailable_reason: 'unpriced', estimated_total_usd: null
    }})
    assert.ok(!unavailableWithFailures.includes(t('quota.unpricedRequests', {count: 2})))
    assert.ok(!textContent(unavailableWithFailures).includes(money.money(40)))
    const missing = {...usage, cost_micros: 0, priced_requests: 0, unpriced_requests: 2}
    const zero = await render({
        usage: missing,
        windowCost: {...windowCost, usage: missing, estimated_total_usd: 0, estimated_remaining_usd: 0}
    })
    assert.ok(zero.includes('—'))
    assert.ok(!zero.includes(t('pricing.costUnknown')))
    assert.ok(!textContent(zero).includes(money.money(0)))
    const repriced = await render({usage: {...usage, repriced_requests: 2, repriced_cost_micros: 1250000}, windowCost: {...windowCost, partial: true}})
    assert.ok(!repriced.includes((locale === 'zh-CN' ? '部分估算' : 'Partial estimate')))
    assert.ok(textContent(repriced).includes(money.money(10)))
    assert.ok(textContent(repriced).includes(money.money(40)))
    const free = await render({usage: {...usage, cost_micros: 0}, windowCost: {...windowCost, estimated_total_usd: 0, estimated_remaining_usd: 0}})
    assert.ok(free.includes(money.money(0)))
    assert.ok(!free.includes(t('pricing.costUnknown')))
    const unavailable = await render({
        usage: null,
        windowCost: {
            ...windowCost,
            usage: null,
            estimated_total_usd: null,
            estimated_remaining_usd: null,
            unavailable_reason: 'missing_snapshot'
        }
    })
    assert.ok(unavailable.includes('—'))
    assert.ok(unavailable.includes(t('quota.costMissingSnapshot')))
    await Promise.all(Object.entries({
        credits: 'quota.costCredits',
        incomplete_history: 'quota.costIncompleteHistory',
        low_usage: 'quota.costLowUsage',
        unpriced: 'quota.costUnpriced',
        no_usage: 'quota.costNoUsage'
    }).map(async ([reason, key]) => {
        const blocked = await render({usage, windowCost: {
            ...windowCost, estimated_total_usd: null, estimated_remaining_usd: null,
            unavailable_reason: reason
        }})
        assert.ok(blocked.includes(t(key)), `${locale}: missing explanation for ${reason}`)
        assert.ok(textContent(blocked).includes(money.money(10)))
        assert.ok(textContent(blocked).includes('—'))
        assert.ok(!textContent(blocked).includes(money.money(40)))
    }))
    const exhausted = await render({usage, windowCost: {
        ...windowCost, estimated_total_usd: 10, estimated_remaining_usd: 0
    }})
    assert.ok(!textContent(exhausted).includes('—'))
    assert.ok(exhausted.includes(`${t('quota.estimatedRemaining')}: ${money.money(0)}`))
    const precision = await render({usage: {...usage, cost_micros: 1234567}})
    assert.ok(textContent(precision).includes(money.money(1.23)))
    assert.ok(precision.includes(money.money(1.234567)))

    setBasis('base')
    assert.equal(basis.value, 'base')
    assert.equal(preference.useQuotaCostBasis().basis.value, 'base')
    const base = await render({usage, windowCost})
    for (const amount of [4, 16, 12]) assert.ok(base.includes(money.money(amount)), base)
    for (const key of ['quota.baseWindowCost', 'quota.baseUsedShort', 'quota.baseCostHint']) assert.ok(base.includes(t(key)), key)
    assert.ok(!textContent(base).includes(money.money(10)))
    assert.ok(!textContent(base).includes(money.money(40)))
    const missingBase = await render({usage: {...usage, base_cost_micros: undefined}, windowCost: {...windowCost, estimated_base_total_usd: null, estimated_base_remaining_usd: null}})
    assert.ok(textContent(missingBase).includes('—'))
    assert.ok(!textContent(missingBase).includes(money.money(10)))
    assert.ok(!textContent(missingBase).includes(money.money(40)))
    const sameBase = await render({usage, windowCost: {...windowCost, estimated_base_total_usd: undefined, estimated_base_remaining_usd: undefined}})
    assert.ok(textContent(sameBase).includes(money.money(40)))
    assert.ok(sameBase.includes(money.money(30)))
    setBasis('api')
    const carried = await render({usage: missing, windowCost: {...windowCost, usage: missing, unknown: true, estimate_source: 'history', previous_at: 100}})
    assert.ok(textContent(carried).includes('—'))
    assert.ok(textContent(carried).includes(money.money(40)))
    assert.ok(carried.includes(t('quota.costHistoryHint')))
    assert.ok(carried.includes(t('quota.costHistoryAsOf', {time: 'time:100'})))
    assert.ok(!textContent(carried).includes(t('quota.costHistoryHint')))
    assert.ok(!carried.includes((locale === 'zh-CN' ? '部分估算' : 'Partial estimate')))

}
// Each language owns its translation closure and loaded components; concurrent SSR never mutates a shared locale.
await Promise.all(['en', 'zh-CN'].map(checkLocale))
console.log('PASS: API/base quota values, shared preference, history estimates, silent missing/partial costs and countdown boundaries in both languages')

function textContent(html) {
    let result = '', start = 0
    while (start < html.length) {
        const open = html.indexOf('<', start)
        if (open === -1) return result + html.slice(start)
        const close = html.indexOf('>', open + 1)
        if (close === -1) return result + html.slice(start)
        result += html.slice(start, open)
        start = close + 1
    }
    return result
}
