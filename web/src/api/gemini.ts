import { request } from './client'
import type { Account } from './types'
import type { GeminiAccountPatch, GeminiSettings, GeminiSettingsPatch, GeminiFlow } from './providers'

const base = '/api/providers/gemini'
const write = (method: string, payload: unknown) => ({method, body: JSON.stringify(payload)})

export const gemini = {
    settings: () => request<GeminiSettings>(`${base}/settings`),
    saveSettings: (patch: GeminiSettingsPatch) => request<GeminiSettings>(`${base}/settings`, write('PUT', patch)),
    start: (input: {accountId: number} | {name?: string; proxyId?: number | null}) => request<GeminiFlow>(`${base}/oauth/start`, write('POST', input)),
    complete: (flow: string, redirectUrl: string) => request<{account: Account}>(`${base}/oauth/${encodeURIComponent(flow)}/complete`, write('POST', {redirectUrl})),
    updateAccount: (id: number, patch: GeminiAccountPatch) => request<unknown>(`${base}/accounts/${id}`, write('PATCH', patch)),
    deleteAccount: (id: number) => request<unknown>(`${base}/accounts/${id}`, {method: 'DELETE'}),
}
