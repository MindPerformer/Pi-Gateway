# Multi-provider Responses routing

Pi-Gateway retains its existing Responses endpoints, including the existing
compatibility paths and the ChatGPT compaction operation. It does not expose
new Google-native or Chat Completions inference endpoints.

## Routing

* ChatGPT remains the default account and rule view. Existing accounts and rules
  stay in that scope. The optional Codex credential remains linked to its
  ChatGPT account; it is not a second inference provider.
* The `gemini` provider first implements the Google AI Ultra subscription. Its
  fixed catalog follows the [Pi adapter reference][pi]. `/v1/models` reports
  reachable models as bare IDs, e.g. `gemini-4-neon`. Configure an explicit,
  unique model alias if a name collides. The request's `model` selects exactly
  one provider. Account, plan, or model errors do not fall back to ChatGPT or
  to any prepaid or billable Google API. ChatGPT's existing internal WS/SSE and
  incremental-to-full recovery is unchanged.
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

The gateway accepts a previous response ID or recognizable unmodified output
items for tool continuation while that state is available on the same gateway
instance (up to 30 minutes, subject to memory bounds). The references are isolated by gateway key, account, and underlying
model. After expiry, restart, eviction, or routing change, incomplete native
state cannot be reconstructed from a bare tool result. The request fails
explicitly rather than re-running an unrelated generation. Full ordinary
text history remains usable without this state. Server-native Google tools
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
