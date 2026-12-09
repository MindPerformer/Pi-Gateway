# Multi-provider Responses routing

Pi-Gateway retains its existing Responses endpoints, including the existing
compatibility paths and the ChatGPT compaction operation. It does not expose
new Google-native or Chat Completions inference endpoints.

## Routing

* ChatGPT and Gemini are registered Responses providers. HTTP and WebSocket
  select a provider before inference; the ChatGPT provider owns its existing
  account pool, normalization, transport and compaction behavior. ChatGPT
  remains the default account and rule view, and old accounts and rules stay in
  that scope. The optional Codex credential remains linked to its ChatGPT
  account; it is not a separate inference provider.
* The `gemini` provider first implements the Google AI Ultra subscription. Its
  fixed catalog follows the [Pi adapter reference][pi]. `/v1/models` reports
  reachable models as bare IDs, e.g. `gemini-4-neon`. A name claimed by both
  providers is ambiguous. To expose it, configure a distinct model mapping
  such as `neon-ultra -> gemini:gemini-4-neon` in gateway settings. Clients
  send only `neon-ultra`; provider qualifiers are never sent upstream.
* The request's `model` selects one provider. Account, plan, and model errors
  are not retried through another provider or a billable Google API. Unknown
  Gemini plan models are not sent to ChatGPT. ChatGPT's existing WS/SSE and
  incremental-to-full recovery is unchanged. Legacy opaque ChatGPT models
  should be listed in a ChatGPT account catalog or configured as an explicit
  mapping when using both providers.
* Gemini supports Responses HTTP/SSE and downstream Responses WebSocket via
  native upstream Interactions SSE. Native ChatGPT compaction is not supported
  on the Gemini route. Unknown or unrepresentable inference options are rejected.
* Account groups, disabled model policy, API-key admission, and statistics
  apply in the gateway. The tracker records Google-reported usage as
  subscription allowance, not a dollar charge or a paid Gemini API estimate.

## Authorization

Use your deployment's own Google-approved AI Ultra OAuth application. Do not
reuse Pi's client credentials or identify Pi-Gateway as Pi. A generic Google
OAuth client or a Google AI Ultra subscription does not by itself enable the
third-party plan-quota endpoint. Configure the gateway's registered app
name/version and Desktop client, then add the Gemini account. Run the
documented Google loopback callback in the user's browser environment; copy
the full loopback URL into the original gateway tab to complete a remote
self-hosted sign-in. Keep the admin session and the in-flight OAuth flow on
the same gateway instance. Use only the deployment/redirect type approved
by Google. The Google
access token is used only for Google inference. Token refresh uses the
credential's DPoP key, never a key imported from Pi.

## Compatibility and rules

The Gemini adapter rebuilds full Interactions input with `store:false` on every
request, including thought, function call, and function result steps. The
Responses bridge emits text, optional reasoning summaries, streamed tool
arguments, and a terminal response. The original native thought signatures
are retained only as bounded process-local protocol state, not printed or
returned. A requested reasoning replay reference represents gateway state only.

Gemini receives only the native Interactions body, not Responses transport,
cache, or identity fields. For a failed client-side function, send the text or
image output as usual and add `"is_error": true` to the
`function_call_output` item. This is an optional Pi-Gateway extension on
the Gemini route; omitted or false is not sent upstream. Do not infer errors
from tool output text. The existing `max_output_tokens` behavior is unchanged:
omit it to use the upstream default, or supply an explicit limit.

The gateway accepts a previous response ID or recognizable unmodified output
items for tool continuation while that state is available on the same gateway
instance (up to 30 minutes, subject to memory bounds). The references are isolated by gateway key, account, and underlying
model. After expiry, restart, eviction, or routing change, incomplete native
state cannot be reconstructed from a bare tool result. The request fails
explicitly rather than re-running an unrelated generation. When Gemini
itself returned an unsigned tool call, authenticated replay of that exact
call uses Pi's native compatibility thought. This does not allow a client to
supply its own signature or omit a signature that actually existed. Full
ordinary text history remains usable without this state. Server-native Google tools
and OpenAI-specific protocol extensions not mapped by this bridge are not
advertised.

Rules have **ChatGPT**, **Gemini**, and **Common** scopes. Existing rules remain
ChatGPT-only. Common rules must be explicitly configured and run before
provider selection; Gemini rules operate on native Interactions input/events,
not on ChatGPT-shaped fields. OAuth, continuation signatures, usage and the
provider route are not writable through rules. A provider mismatch in capture
replay is an error.

These interfaces can add a developer-key or Vertex adapter separately; neither
is an implicit fallback for Ultra.

[pi]: https://github.com/earendil-works/pi/pull/12614
