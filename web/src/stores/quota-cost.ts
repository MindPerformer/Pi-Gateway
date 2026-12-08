import { readonly, ref } from 'vue'

export type QuotaCostBasis = 'api' | 'base'

const storageKey = 'pi-gateway-quota-cost-basis'

function storedBasis(): QuotaCostBasis {
    try {
        return localStorage.getItem(storageKey) === 'base' ? 'base' : 'api'
    } catch {
        return 'api'
    }
}

const basis = ref<QuotaCostBasis>(storedBasis())

export function useQuotaCostBasis() {
    function setBasis(value: QuotaCostBasis) {
        basis.value = value
        try {
            localStorage.setItem(storageKey, value)
        } catch { /* The selection still works when browser storage is unavailable. */ }
    }

    return { basis: readonly(basis), setBasis }
}
