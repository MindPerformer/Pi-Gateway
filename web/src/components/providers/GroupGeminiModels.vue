<script setup lang="ts">
import {onMounted, ref} from 'vue'
import {gemini} from '../../api/gemini'
import {useI18n} from '../../i18n'
defineProps<{disabled?: boolean}>()
const emit = defineEmits<{catalog: [ids: string[]]}>()
const selected = defineModel<string[]>({required: true})
const {t} = useI18n(), models = ref<string[]>([]), error = ref('')
async function load() {
    error.value = ''
    try { models.value = (await gemini.settings()).models; emit('catalog', models.value) }
    catch (e) { error.value = e instanceof Error ? e.message : t('stats.loadFailed') }
}
onMounted(load)
</script>
<template>
    <fieldset class="space-y-2" :disabled="disabled">
        <legend class="label">{{ t('providers.disabledModels') }}</legend>
        <p v-if="error" class="notice notice-error" role="alert">{{ error }} <button type="button" class="btn btn-sm" @click="load">{{ t('common.refresh') }}</button></p>
        <label v-for="model in models" :key="model" class="flex items-center gap-2 font-mono text-xs"><input v-model="selected" type="checkbox" :value="model" />{{ model }}</label>
    </fieldset>
</template>
