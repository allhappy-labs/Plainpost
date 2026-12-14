# model-gateway-v1

The model gateway's shared behaviour (`docs/plans/2026-11-19-agent-actions-design.md`, §5 and §6): what a vendor's reply
says it used, and which provider a call may go to.

- `fixtures/usage.json`: a vendor's whole response (`response`) or a streamed reply's lines (`stream`) → the usage
  record's tokens, or `null` when the reply reports none. `inputTokens` is the prompt neither read from nor written
  to the cache, so `inputTokens + cacheReadTokens + cacheWriteTokens` is the whole prompt (Anthropic reports it that
  way; OpenAI's `input_tokens` and OpenRouter's `prompt_tokens` include the cached parts, which are taken out).
  `outputTokens` includes thinking. Streams: Anthropic's `message_start` then `message_delta` (cumulative; its fields
  replace earlier ones), OpenAI's `response.completed` / `response.incomplete` / `response.failed`, OpenRouter's
  chunk with a top-level `usage`. OpenRouter sends it on every reply with no request parameter (its
  `usage: {include: true}` is deprecated and does nothing); the extra fields it documents (`cost`,
  `cost_details`, `audio_tokens`, reasoning details) are not part of the record and are ignored.
  `webSearchRequests` (absent is 0) is the searches a vendor's web search server tool ran, billed per search apart
  from tokens: Anthropic's and OpenRouter's `usage.server_tool_use.web_search_requests` (OpenRouter's Responses-shaped
  replies say `server_tool_use_details`; its `tool_calls_requested` is not added), and for OpenAI the reply's
  `web_search_call` output items (whole, or `response.completed`'s `response.output`). The Central proxy meters it;
  those cases are pending for Swift (`server-tool-metering`) until the apps record it.
- `fixtures/provider-policy.json`: a provider policy, a call and a provider → `allow`, or `deny` with a reason. The
  order: `plainpostOnly` (local providers stay allowed), then `allowedProviders`, then, for a call carrying mail,
  `isPermittedMailProcessor` (a local provider, or a vendor the user connected with their own key) and
  `mailContentProviders`. A null or absent list is no limit. All fields empty is `ProviderPolicy.standalone`,
  today's behaviour. `isPermittedMailProcessor` also takes `plainpost`: Plainpost-provided models through the Central proxy, which keeps
  no content (`plainpost-reads-mail`, pending on the Swift side until its plainpost vendor exists).

Readers: Swift `Tests/PlainpostAITests/ModelGatewayVectorTests.swift` (in `VECTOR_TESTS`, so macOS and iOS); Go
`Services/PlainpostHosted/internal/central/modelgateway/vectors_test.go`, the Central model proxy's (slice 13), run by
the gate's "go hosted TestVector*" step.

BYOK usage records stay on the device (owner decision O3 A). The Central proxy meters only calls billed to Plainpost
(`billing: plainpost`), per person and organisation.
