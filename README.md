# Allowance

Allowance is an LLM gateway that will cap each end user's spend by subscription tier. Today it is an OpenAI-compatible proxy for `POST /v1/chat/completions`. Clients authenticate with an app key and must send `X-End-User-ID`.

Run the mock provider and point the gateway at it:

```sh
MOCK_CHUNKS=10 MOCK_CHUNK_DELAY=200ms go run ./cmd/mockprovider   # :9090; MOCK_DELAY sets time to first byte

OPENAI_BASE_URL=http://localhost:9090 OPENAI_API_KEY=sk-test \
GATEWAY_APP_KEYS=riven:riven-key,locy:locy-key go run ./cmd/allowance   # :8080, GATEWAY_ADDR to change

curl -N localhost:8080/v1/chat/completions -H 'Authorization: Bearer riven-key' -H 'X-End-User-ID: u1' \
  -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}],"stream":true}'
```

Test with `go test -race ./...`.
