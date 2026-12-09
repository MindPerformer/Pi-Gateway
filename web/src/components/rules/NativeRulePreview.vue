<script setup lang="ts">
import {ref, watch, useId, onUnmounted} from 'vue'
import {rulesFor} from '../../api/client'
import type {RuleProvider} from '../../api/providers'
import type {Rule} from '../../api/rules'
import {safeParseJSON} from '../../utils/ruleEditor'
import {useI18n} from '../../i18n'

const props = defineProps<{provider: Exclude<RuleProvider, 'chatgpt'>; rule: Rule; disabled?: boolean}>()
const {t} = useI18n(), id = useId()
const sample = ref(''), result = ref(''), error = ref(''), pending = ref(false)
let seq = 0
function clearResult() { seq++; result.value = ''; error.value = ''; pending.value = false }
watch(() => [props.provider, props.rule.phase], () => {
    const body = props.provider === 'common' ? {model: 'example-model', input: 'Hello'} : props.rule.phase === 'response_event'
        ? {event_type: 'step.delta', index: 0, delta: {type: 'text', text: 'Example'}} : {model: 'gemini-4-neon', generation_config: {max_output_tokens: 512}}
    sample.value = JSON.stringify(body, null, 2)
}, {immediate: true})
watch([sample, () => props.rule, () => props.disabled], clearResult, {deep: true, flush: 'sync'})
onUnmounted(clearResult)
async function preview() {
    if (pending.value || props.disabled) return
    const version = ++seq
    error.value = ''; result.value = ''; pending.value = true
    try {
        const body = safeParseJSON(sample.value)
        const object = body && typeof body === 'object' && !Array.isArray(body) ? body : {}
        const response = await rulesFor(props.provider).simulateRules({rule: props.rule, phase: props.rule.phase, input: {
            body, client_body: props.provider === 'common' ? body : undefined,
            model: typeof object.model === 'string' ? object.model : undefined,
            event_type: typeof object.event_type === 'string' ? object.event_type : undefined,
        }})
        if (version !== seq) return
        if (response.error || !response.valid) error.value = response.error || JSON.stringify(response.errors)
        else result.value = JSON.stringify(response.result, null, 2)
    } catch (e) { if (version === seq) error.value = e instanceof Error ? e.message : t('providers.previewFailed') }
    finally { if (version === seq) pending.value = false }
}
</script>
<template>
    <details class="rounded-lg border border-[color:var(--color-line)] p-3 space-y-2">
        <summary class="cursor-pointer font-medium text-sm">{{ t('providers.preview') }}</summary>
        <p class="text-xs text-[color:var(--color-ink-muted)]">{{ t('providers.previewHint') }}</p>
        <label class="label" :for="id">{{ t('providers.previewInput') }}</label>
        <textarea :id="id" v-model="sample" class="input font-mono text-xs" rows="6" spellcheck="false" />
        <button type="button" class="btn" :disabled="pending || disabled" @click="preview">{{ t('rules.simulate') }}</button>
        <p v-if="error" role="alert" class="notice notice-error">{{ error }}</p>
        <pre v-if="result" data-testid="provider-preview-result" class="max-h-72 overflow-auto text-xs">{{ result }}</pre>
    </details>
</template>
