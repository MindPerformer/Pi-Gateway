<script setup lang="ts">
import {computed, ref, useId} from 'vue'
import { Plus, RefreshCw, Search } from 'lucide-vue-next'
import {gemini} from '../../api/gemini'
import type {Account, AccountGroup, SavedProxy} from '../../api/types'
import type {GeminiSettings} from '../../api/providers'
import {useI18n} from '../../i18n'
import {useToastStore} from '../../stores/ui'
import {accountStatusLabel} from '../../utils/uiOptions'
import Badge from '../Badge.vue'
import Modal from '../Modal.vue'

const props = defineProps<{accounts: Account[]; groups: AccountGroup[]; groupsLoaded: boolean; proxies: SavedProxy[]; proxiesLoaded: boolean; settings?: GeminiSettings; settingsError: string; loading: boolean; loaded: boolean}>()
const emit = defineEmits<{create: []; reauth: [account: Account]; reload: []}>()
const {t} = useI18n(), toast = useToastStore(), id = useId()
const search = ref(''), pending = ref(false), edit = ref<Account>()
const form = ref({name: '', proxy: '', groups: [] as number[], disabled: [] as string[]})
const visible = computed(() => {
    const q = search.value.trim().toLowerCase()
    return props.accounts.filter(a => !q || `${a.name} ${a.email}`.toLowerCase().includes(q))
})
function editAccount(a: Account) {
    edit.value = a
    form.value = {name: a.name, proxy: String(a.proxy_id ?? ''), groups: [...(a.group_ids ?? [])], disabled: [...(a.disabled_models ?? [])]}
}
async function change(action: () => Promise<unknown>) {
    if (pending.value) return
    pending.value = true
    try { await action(); edit.value = undefined; emit('reload') }
    catch (e) { toast.error(e instanceof Error ? e.message : t('providers.settingsError')) }
    finally { pending.value = false }
}
function save() {
    const a = edit.value
    if (!a) return
    const value = form.value
    void change(() => gemini.updateAccount(a.id, {
        name: value.name.trim(),
        ...(props.groupsLoaded ? {groupIds: value.groups} : {}),
        ...(props.proxiesLoaded ? {proxyId: value.proxy ? Number(value.proxy) : null} : {}),
        ...(props.settings ? {disabledModels: value.disabled} : {}),
    }))
}
function remove(a: Account) {
    if (confirm(t('accounts.deleteConfirm', {name: a.name}))) void change(() => gemini.deleteAccount(a.id))
}
</script>
<template>
    <div v-if="settingsError" role="alert" class="notice notice-error">{{ settingsError }}</div>
    <div v-else-if="settings && !settings.configured" class="notice">
        <strong>{{ t('providers.notConfigured') }}</strong><p>{{ t('providers.settingsHint') }} <RouterLink class="underline" to="/settings#gemini-provider">{{ t('providers.configure') }}</RouterLink></p>
    </div>
    <section class="card panel-content space-y-4" :aria-label="t('providers.geminiAccounts')">
        <header class="flex flex-wrap items-start justify-between gap-3">
            <div><h2 class="section-title !mb-1">{{ t('providers.geminiAccounts') }}</h2><p class="text-xs text-[color:var(--color-ink-muted)]">{{ t('providers.geminiAccountsHint') }}</p></div>
            <div class="flex gap-2"><button type="button" class="btn btn-ghost" :disabled="loading || pending" :aria-label="t('common.refresh')" @click="emit('reload')"><RefreshCw :size="16" aria-hidden="true" /></button><button type="button" class="btn btn-primary" @click="emit('create')"><Plus :size="16" aria-hidden="true" />{{ t('accounts.add') }}</button></div>
        </header>
        <label v-if="accounts.length" class="search-field"><Search :size="16" aria-hidden="true" /><input v-model="search" type="search" class="input" :placeholder="t('accounts.search')" :aria-label="t('accounts.search')" /></label>
        <p v-if="!visible.length && loaded" class="empty-state">{{ t(accounts.length ? 'providers.noMatches' : 'providers.geminiEmpty') }}</p>
        <output v-else-if="!loaded && loading" class="text-xs">{{ t('stats.loading') }}</output>
        <ul v-if="visible.length" class="divide-y divide-[color:var(--color-line)]">
            <li v-for="a in visible" :key="a.id" class="flex flex-wrap items-center justify-between gap-4 py-3">
                <div class="min-w-0"><strong class="break-all">{{ a.name || a.email }}</strong>
                    <p v-if="a.email && a.email !== a.name" class="text-xs break-all text-[color:var(--color-ink-muted)]">{{ a.email }}</p>
                    <div class="mt-2 flex flex-wrap gap-2"><Badge tone="info">Gemini</Badge><Badge>{{ t('providers.aiUltra') }}</Badge>
                        <Badge :tone="a.enabled && a.status === 'ready' ? 'success' : 'neutral'">{{ a.enabled ? accountStatusLabel(a.status) : t('common.disabled') }}</Badge></div>
                </div>
                <div class="flex flex-wrap gap-2"><button class="btn" type="button" :disabled="pending" @click="editAccount(a)">{{ t('accounts.edit') }}</button>
                    <button class="btn" type="button" :disabled="pending" @click="change(() => gemini.updateAccount(a.id, {enabled: !a.enabled}))">{{ t(a.enabled ? 'accounts.disable' : 'accounts.enable') }}</button>
                    <button class="btn" type="button" :disabled="pending" @click="emit('reauth', a)">{{ t('providers.reauth') }}</button>
                    <button class="btn btn-ghost" type="button" :disabled="pending" @click="remove(a)">{{ t('common.delete') }}</button></div>
            </li>
        </ul>
    </section>
    <section v-if="settings" class="card panel-content space-y-2">
        <h2 class="section-title !mb-0">{{ t('providers.modelCatalog') }}</h2><p class="text-xs text-[color:var(--color-ink-muted)]">{{ t('providers.modelHint') }}</p>
        <div class="flex flex-wrap gap-2"><Badge v-for="model in settings.models" :key="model" mono>{{ model }}</Badge></div>
    </section>
    <Modal :open="!!edit" :title="t('providers.editGemini')" @close="!pending && (edit = undefined)">
        <form v-if="edit" class="space-y-4" @submit.prevent="save">
            <div><label class="label" :for="`${id}-name`">{{ t('accounts.wizard.name') }}</label><input :id="`${id}-name`" v-model="form.name" class="input" /></div>
            <div><label class="label" :for="`${id}-proxy`">{{ t('accounts.wizard.proxy') }}</label><select :id="`${id}-proxy`" v-model="form.proxy" class="input" :disabled="!proxiesLoaded">
                <option value="">{{ t('providers.defaultProxy') }}</option><option v-for="p in proxies" :key="p.id" :value="String(p.id)">{{ p.name }}</option></select></div>
            <fieldset v-if="groupsLoaded && groups.length" class="space-y-2"><legend class="label">{{ t('accounts.groups') }}</legend>
                <label v-for="g in groups" :key="g.id" class="flex items-center gap-2 text-sm"><input v-model="form.groups" type="checkbox" :value="g.id" />{{ g.name }}</label></fieldset>
            <fieldset v-if="settings?.models.length" class="space-y-2"><legend class="label">{{ t('providers.disabledModels') }}</legend>
                <label v-for="m in settings.models" :key="m" class="flex items-center gap-2 font-mono text-xs"><input v-model="form.disabled" type="checkbox" :value="m" />{{ m }}</label></fieldset>
            <div class="flex justify-end gap-2"><button type="button" class="btn" :disabled="pending" @click="edit = undefined">{{ t('common.cancel') }}</button><button type="submit" class="btn btn-primary" :disabled="pending">{{ t('common.save') }}</button></div>
        </form>
    </Modal>
</template>
