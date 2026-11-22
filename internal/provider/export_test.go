package provider

import "github.com/abmbodj/allowance/internal/openai"

// AnthropicDecoder lets tests decode a Messages stream without preparing a request.
func AnthropicDecoder(model string, stream, includeUsage bool) openai.Decoder {
	return newAnthropicDecoder(model, stream, includeUsage)
}

// GeminiDecoder lets tests decode a streamGenerateContent body without preparing a request.
func GeminiDecoder(model string, stream, includeUsage bool) openai.Decoder {
	return newGeminiDecoder(model, stream, includeUsage)
}
