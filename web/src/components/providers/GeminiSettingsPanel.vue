<script setup lang="ts">
import {nextTick, onMounted, ref} from 'vue'
import {ChevronRight, Settings2} from 'lucide-vue-next'
import {gemini} from '../../api/gemini'
import type {GeminiSettings} from '../../api/providers'
import {useI18n} from '../../i18n'
import {useToastStore} from '../../stores/ui'

const {t} = useI18n()
const toast = useToastStore()
const panel = ref<HTMLDetailsElement>()
const config = ref<GeminiSettings>()
const form = ref({clientId: '', appName: '', appVersion: ''})
const secret = ref(''), clear = ref(false), busy = ref(false), error = ref('')
function apply(value: GeminiSettings) {
    config.value = value
    form.value = {clientId: value.clientId, appName: value.appName, appVersion: value.appVersion}
    secret.value = ''; clear.value = false
}
async function load() {
    if (busy.value) return
    busy.value = true; error.value = ''
    try { apply(await gemini.settings()) }
    catch (e) { error.value = e instanceof Error ? e.message : t('stats.loadFailed') }
    finally { busy.value = false }
}
async function save() {
    if (busy.value || !config.value) return
    busy.value = true; error.value = ''
    try {
        await gemini.saveSettings({...form.value, ...(clear.value || secret.value ? {clientSecret: clear.value ? '' : secret.value} : {})})
        secret.value = ''; clear.value = false
        apply(await gemini.settings())
        toast.success(t('settings.saved'))
    } catch (e) { error.value = e instanceof Error ? e.message : t('providers.settingsError') }
    finally { busy.value = false }
}
function toggle() { if (panel.value?.open && !config.value) void load() }
onMounted(async () => {
    if (window.location.hash !== '#gemini-provider' || !panel.value) return
    panel.value.open = true
    await nextTick()
    panel.value.scrollIntoView({block: 'start'})
})
</script>
<template>
    <details id="gemini-provider" ref="panel" class="card panel-content" @toggle="toggle">
        <summary class="section-title cursor-pointer"><Settings2 aria-hidden="true" />{{ t('providers.geminiSettings') }}<ChevronRight class="gemini-disclosure ml-auto" aria-hidden="true" /></summary>
        <p class="mt-2 text-xs text-[color:var(--color-ink-muted)]">{{ t('providers.settingsHint') }}</p>
        <div v-if="error" class="notice notice-error mt-3" role="alert">{{ error }}</div>
        <button v-if="error && !config" class="btn mt-2" type="button" @click="load">{{ t('common.refresh') }}</button>
        <form v-if="config" class="mt-4 space-y-3" @submit.prevent="save">
            <p class="text-xs">{{ t(config.configured ? 'providers.configured' : 'providers.notConfigured') }}</p>
            <div><label class="label" for="gemini-client-id">Google OAuth Client ID</label><input id="gemini-client-id" v-model.trim="form.clientId" class="input" autocomplete="off" spellcheck="false" /></div>
            <div><label class="label" for="gemini-client-secret">Google OAuth Client Secret</label><input id="gemini-client-secret" v-model="secret" type="password" class="input" :disabled="clear" autocomplete="new-password" :placeholder="t(config.clientSecretConfigured ? 'providers.keepSecret' : 'providers.secretOptional')" /></div>
            <label v-if="config.clientSecretConfigured" class="flex items-center gap-2 text-xs"><input v-model="clear" type="checkbox" />{{ t('providers.clearSecret') }}</label>
            <div><label class="label" for="gemini-app-name">{{ t('providers.appName') }}</label><input id="gemini-app-name" v-model.trim="form.appName" class="input" autocomplete="off" spellcheck="false" /></div>
            <div><label class="label" for="gemini-app-version">{{ t('providers.appVersion') }}</label><input id="gemini-app-version" v-model.trim="form.appVersion" class="input" autocomplete="off" spellcheck="false" /></div>
            <button type="submit" class="btn btn-primary" :disabled="busy">{{ t('providers.saveGemini') }}</button>
        </form>
        <output v-else-if="busy" class="mt-3 text-xs">{{ t('stats.loading') }}</output>
    </details>
</template>

<style scoped>
details[open] .gemini-disclosure { transform: rotate(90deg); }
summary { list-style: none; }
summary::-webkit-details-marker { display: none; }
</style>
