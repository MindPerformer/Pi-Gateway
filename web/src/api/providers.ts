export const accountProviders = ['chatgpt', 'gemini'] as const
export type AccountProvider = typeof accountProviders[number]
export const ruleProviders = [...accountProviders, 'common'] as const
export type RuleProvider = typeof ruleProviders[number]

export function providerPath(path: string, scope?: RuleProvider | 'all') {
    if (!scope) return path
    return `${path}${path.includes('?') ? '&' : '?'}provider=${scope}`
}

// Old account records predate provider IDs and belong to ChatGPT, not Gemini.
export function accountInProvider(account: {provider?: string}, provider: AccountProvider) {
    return (account.provider || 'chatgpt') === provider
}

// Global reports can contain identical display names. Preserve legacy ChatGPT labels.
export function reportAccountName(account: {provider?: string; name: string}) {
    return account.provider === 'gemini' ? `${account.name} · Gemini` : account.name
}

export interface GeminiSettings {
    clientId: string; clientSecretConfigured: boolean; appName: string; appVersion: string; configured: boolean; models: string[]
}
export interface GeminiSettingsPatch {
    clientId: string; appName: string; appVersion: string; clientSecret?: string
}
export interface GeminiFlow {
    flowId: string; authUrl: string; redirectUri: string; expiresAt: string
}
export interface GeminiAccountPatch {
    name?: string; enabled?: boolean; groupIds?: number[]; proxyId?: number | null; disabledModels?: string[]
}
