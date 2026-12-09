<script setup lang="ts" generic="T extends RuleProvider">
import type { RuleProvider } from '../../api/providers'
import { useI18n } from '../../i18n'

const props = defineProps<{ value: T; choices: readonly T[]; label: string; prefix: string; disabled?: boolean }>()
const emit = defineEmits<{ select: [value: T] }>()
const { t } = useI18n()

function keydown(event: KeyboardEvent, index: number) {
    const length = props.choices.length
    const next = {ArrowLeft: (index + length - 1) % length, ArrowRight: (index + 1) % length, Home: 0, End: length - 1}[event.key]
    if (next === undefined || props.disabled) return
    event.preventDefault()
    document.getElementById(`${props.prefix}-${props.choices[next]}`)?.focus()
    emit('select', props.choices[next]!)
}
</script>
<template>
    <div class="provider-tabs" role="tablist" :aria-label="label">
        <button v-for="(choice, index) in choices" :key="choice" :id="`${prefix}-${choice}`"
            type="button" role="tab" :aria-selected="choice === value" :aria-controls="`${prefix}-panel`"
            :tabindex="choice === value ? 0 : -1" :disabled="disabled"
            @click="emit('select', choice)" @keydown="keydown($event, index)">{{ t(`providers.${choice}`) }}</button>
    </div>
</template>
<style scoped>
.provider-tabs { display: flex; flex-wrap: wrap; align-items: center; gap: 4px; border-bottom: 1px solid var(--color-line); }
.provider-tabs button { margin-bottom: -1px; min-height: 42px; padding: 7px 14px; background: none; color: var(--color-ink-muted); font-size: 13px; font-weight: 600; border: 0; border-bottom: 2px solid transparent; cursor: pointer; }
.provider-tabs button[aria-selected=true] { color: var(--color-ink); border-color: var(--color-accent); }
.provider-tabs button:focus-visible { outline: 2px solid var(--color-accent); outline-offset: -3px; }
.provider-tabs button:disabled { opacity: .65; cursor: wait; }
</style>
