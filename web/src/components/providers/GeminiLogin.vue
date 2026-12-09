<script setup lang="ts">
import {computed, ref, onUnmounted, useId} from 'vue'
import {gemini} from '../../api/gemini'
import type {GeminiFlow, GeminiSettings} from '../../api/providers'
import type {SavedProxy} from '../../api/types'
import {useI18n} from '../../i18n'

const props = defineProps<{accountId?: number; accountName?: string; settings?: GeminiSettings; settingsError: string; proxies: SavedProxy[]; proxiesLoaded: boolean}>()
const emit = defineEmits<{done: []; cancel: []; lock: [locked: boolean]; reload: []}>()
const {t} = useI18n()
const form = useId()
const flow = ref<GeminiFlow>(), name = ref(''), proxy = ref(''), redirect = ref(''), busy = ref(false), error = ref('')
const ready = computed(() => !!props.settings?.configured)
let present = true
onUnmounted(() => { present = false })
async function start() {
    if (busy.value || !ready.value) return
    busy.value = true; emit('lock', true); error.value = ''
    try {
        const started = await gemini.start(props.accountId ? {accountId: props.accountId} : {name: name.value.trim() || undefined, proxyId: proxy.value ? Number(proxy.value) : null})
        if (present) flow.value = started
    } catch (e) {
        if (present) { error.value = e instanceof Error ? e.message : t('accounts.wizard.failed'); emit('lock', false) }
    } finally { if (present) busy.value = false }
}
async function complete() {
    if (!flow.value || !redirect.value.trim() || busy.value) return
    busy.value = true; error.value = ''
    try {
        await gemini.complete(flow.value.flowId, redirect.value.trim())
        if (present) { redirect.value = ''; emit('done') }
    } catch (e) { if (present) error.value = e instanceof Error ? e.message : t('accounts.wizard.failed') }
    finally { if (present) busy.value = false }
}
function reset() { flow.value = undefined; redirect.value = ''; error.value = ''; emit('lock', false) }
</script>
<template>
    <form class="space-y-4" @submit.prevent="flow ? complete() : start()">
        <p class="text-sm">{{ t('providers.geminiFlowHint') }}</p>
        <div v-if="settingsError" role="alert" class="notice notice-error">{{ settingsError }} <button class="btn btn-ghost" type="button" @click="emit('reload')">{{ t('common.refresh') }}</button></div>
        <div v-else-if="settings && !ready" class="notice"><p>{{ t('providers.notConfigured') }}</p><RouterLink class="underline" to="/settings#gemini-provider">{{ t('providers.configure') }}</RouterLink></div>
        <output v-else-if="!settings">{{ t('stats.loading') }}</output>
        <p v-if="!flow" class="text-xs text-[color:var(--color-ink-muted)]">{{ t('providers.privacy') }} <a href="https://ai.google.dev/gemini-api/terms#unpaid-services" target="_blank" rel="noopener noreferrer" class="underline">{{ t('providers.unpaidTerms') }}</a></p>
        <p v-if="accountId" class="text-xs">{{ t('providers.reauthHint', {name: accountName || String(accountId)}) }}</p>
        <template v-if="!flow && !accountId">
            <div><label class="label" :for="`${form}-name`">{{ t('accounts.wizard.name') }}</label><input :id="`${form}-name`" v-model="name" class="input" :placeholder="t('accounts.wizard.namePlaceholder')" /></div>
            <div><label class="label" :for="`${form}-proxy`">{{ t('accounts.wizard.proxy') }}</label><select :id="`${form}-proxy`" v-model="proxy" class="input" :disabled="!proxiesLoaded"><option value="">{{ t('providers.defaultProxy') }}</option><option v-for="item in proxies" :key="item.id" :value="String(item.id)">{{ item.name }}</option></select></div>
        </template>
        <template v-else-if="flow">
            <a class="btn" :href="flow.authUrl" target="_blank" rel="noopener noreferrer">{{ t('providers.openGoogle') }}</a>
            <div><label class="label" :for="`${form}-redirect`">{{ t('providers.redirect') }}</label><p class="mb-2 text-xs">{{ t('providers.pasteRedirect', {url: flow.redirectUri}) }}</p>
            <textarea :id="`${form}-redirect`" v-model="redirect" rows="2" class="input font-mono" autocomplete="off" spellcheck="false" required /></div>
        </template>
        <p v-if="error" role="alert" class="notice notice-error">{{ error }}</p>
        <div class="flex flex-wrap justify-end gap-2">
            <button type="button" class="btn" @click="emit('cancel')">{{ t('common.cancel') }}</button>
            <button v-if="flow" type="button" class="btn" :disabled="busy" @click="reset">{{ t('accounts.wizard.restart') }}</button>
            <button type="submit" class="btn btn-primary" :disabled="busy || !ready || (flow && !redirect.trim())">{{ t(flow ? 'providers.complete' : 'providers.startGoogle') }}</button>
        </div>
    </form>
</template>
