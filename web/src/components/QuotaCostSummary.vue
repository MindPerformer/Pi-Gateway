<script setup lang="ts">
import type { AccountUsageCost, QuotaWindowCost } from '../api/types'
import { money } from '../api/stats-format'
import { useI18n } from '../i18n'
import { formatTime } from '../stores/ui'
import { useQuotaCostBasis } from '../stores/quota-cost'
import { computed } from 'vue'

const props = defineProps<{ usage: AccountUsageCost | null | undefined; windowCost?: QuotaWindowCost; compact?: boolean; cycleLabel?: string }>()
const { t } = useI18n()
const { basis } = useQuotaCostBasis()
const unknown = computed(() => !!props.windowCost?.unknown || (!!props.usage?.unpriced_requests && !props.usage.priced_requests && !props.usage.repriced_requests))
const recorded = computed(() => {
 if (!props.usage || unknown.value) return null
 const micros = basis.value === 'base' ? props.usage.base_cost_micros : props.usage.cost_micros
 return micros == null ? null : micros / 1e6
})
const fromObservedRatio = computed(() => props.windowCost?.estimate_method === 'observed_ratio')
const fromCleanDelta = computed(() => props.windowCost?.estimate_method === 'clean_delta')
const estimateAvailable = computed(() => !unknown.value || props.windowCost?.estimate_source === 'history' || fromCleanDelta.value)
const estimated = computed(() => !estimateAvailable.value ? null : basis.value === 'base' && props.windowCost?.estimated_base_total_usd !== undefined ? props.windowCost.estimated_base_total_usd : props.windowCost?.estimated_total_usd)
const remaining = computed(() => !estimateAvailable.value ? null : basis.value === 'base' && props.windowCost?.estimated_base_remaining_usd !== undefined ? props.windowCost.estimated_base_remaining_usd : props.windowCost?.estimated_remaining_usd)
const minimum = computed(() => props.windowCost?.estimate_minimum)
const minimumTotal = computed(() => basis.value === 'base' ? minimum.value?.base_total_usd : minimum.value?.total_usd)
const minimumRemaining = computed(() => basis.value === 'base' ? minimum.value?.base_remaining_usd : minimum.value?.remaining_usd)
const displayTotal = computed(() => estimated.value ?? minimumTotal.value)
const displayRemaining = computed(() => remaining.value ?? minimumRemaining.value)
const usedLabel = computed(() => t(basis.value === 'base' ? 'quota.baseUsedShort' : props.windowCost ? 'quota.cycleUsedShort' : 'quota.usedShort'))
const recordedLabel = computed(() => t(basis.value === 'base' ? (props.windowCost ? 'quota.baseWindowCost' : 'quota.baseRecordedCost') : (props.windowCost ? 'quota.windowCost' : 'quota.recordedCost')))
function shortMoney(value: number | null | undefined) {
 return money(value == null ? null : Number(value.toFixed(2)))
}
const reasons: Record<string, string> = {
 missing_window: 'quota.costMissingWindow', missing_snapshot: 'quota.costMissingSnapshot',
 query_failed: 'quota.costQueryFailed', expired: 'quota.costExpired',
 no_consumption: 'quota.costNoConsumption',
 credits: 'quota.costCredits', incomplete_history: 'quota.costIncompleteHistory',
 low_usage: 'quota.costLowUsage', unpriced: 'quota.costUnpriced', no_usage: 'quota.costNoUsage',
}
const hint = computed(() => [
 props.cycleLabel,
 `${recordedLabel.value}: ${money(recorded.value)}`,
 props.windowCost ? `${t('quota.estimatedTotal')}: ${money(displayTotal.value)}` : '',
 props.windowCost ? `${t('quota.estimatedRemaining')}: ${money(displayRemaining.value)}` : '',
 t(basis.value === 'base' ? 'quota.baseCostHint' : props.windowCost ? 'quota.windowCostHint' : 'quota.costHint'),
 props.windowCost ? t(fromObservedRatio.value ? 'quota.costObservedRatioHint' : minimum.value ? 'quota.costConservativeEstimateHint' : 'quota.costEstimateHint') : '',
 props.windowCost?.as_of ? t('quota.costAsOf', { time: formatTime(props.windowCost.as_of) }) : '',
 !minimum.value && props.windowCost?.unavailable_reason && reasons[props.windowCost.unavailable_reason] ? t(reasons[props.windowCost.unavailable_reason]!) : '',
 props.windowCost?.estimate_source === 'history' ? t('quota.costHistoryHint') : '',
 props.windowCost?.estimate_source === 'history' && props.windowCost.previous_at ? t('quota.costHistoryAsOf', {time: formatTime(props.windowCost.previous_at)}) : '',
].filter(Boolean).join('\n'))
</script>

<template>
 <span class="cost-summary" :class="{ compact }" :title="hint">
  <span class="cost-used">{{ usedLabel }} <strong>{{ shortMoney(recorded) }}</strong></span>
  <span v-if="windowCost" class="cost-estimate">{{ t('quota.estimateShort') }} <strong>{{ shortMoney(displayTotal) }}</strong></span>
 </span>
</template>

<style scoped>
.cost-summary { display: inline-flex; flex-wrap: wrap; align-items: baseline; gap: 4px 10px; font-size: 11px; line-height: 1.4; vertical-align: baseline; }
.cost-summary > span { white-space: nowrap; }
.cost-summary strong { font-family: var(--font-mono); font-weight: 650; }
.cost-used { color: var(--color-success); }
.cost-estimate { color: var(--color-info); }
.compact { gap: 4px 8px; font-size: 10px; }
.cost-summary:focus-visible { outline: 1px solid var(--color-accent); outline-offset: 3px; border-radius: 3px; }
</style>
