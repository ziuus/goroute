package catalog

// ImageFormats are the image generation protocols pkg/media can execute.
var ImageFormats = map[string]bool{
	"openai":            true, // OpenAI-style JSON /v1/images/generations
	"xai-image":         true,
	"black-forest-labs": true, // async create + polling_url
	"stability-ai":      true, // multipart, binary image response
	"fal-ai":            true, // fal.run synchronous/queue result
	"ideogram-image":    true,
	"recraft":           true,
	"minimax-image":     true,
	"hyperbolic":        true,
	"nvidia-nim":        true,
	"gemini-ai-image":   true,
	"huggingface-image": true,
	"segmind":           true, // POST /v1/{model}, raw image bytes
	"nanobanana":        true, // async submit + record-info poll
}

// VideoFormats are the video generation protocols pkg/media can execute.
var VideoFormats = map[string]bool{
	"xai-video":       true,
	"minimax-video":   true,
	"runwayml":        true,
	"dashscope-video": true,
	"together-video":  true,
	"fal-ai-video":    true,
	"segmind":         true, // POST /v1/{model}, raw video bytes
}

// MusicFormats are the music generation protocols pkg/media can execute.
var MusicFormats = map[string]bool{
	"elevenlabs-music": true, // POST /v1/music, binary audio reply
	"minimax-music":    true, // synchronous music_generation, hex/url audio
	"gemini-lyria":     true, // Gemini :generateContent inline audio part
	"vertex-lyria":     true, // Vertex :predict bytesBase64Encoded
	"fal-ai-music":     true, // fal queue submit + poll + result URL
	"kie-music":        true, // KIE task create + recordInfo poll
	"udio-music":       true, // cookie session, generate-proxy + song poll
	"comfyui":          true, // workflow submit + history poll + /view download
	"syntx-music":      true, // SYNTX chat + audio/generate + message poll
}

// OCRFormats are the OCR protocols pkg/ocr can execute.
var OCRFormats = map[string]bool{
	"mistral":         true, // Mistral /v1/ocr passthrough
	"azure-di":        true, // async analyze + Operation-Location poll
	"vertex-deepseek": true, // OpenAI chat shape on a deployed Vertex endpoint
}

// UpscaleFormats are the image upscale protocols pkg/upscale can execute.
var UpscaleFormats = map[string]bool{
	"stability-upscale": true, // multipart stable-image upscale (creative polls)
	"topaz-upscale":     true, // Topaz /image/v1/enhance multipart
	"syntx-upscale":     true, // SYNTX design/generate + message poll
}

func ImageFormatSupported(format string) bool { return ImageFormats[format] }

func VideoFormatSupported(format string) bool { return VideoFormats[format] }

func MusicFormatSupported(format string) bool { return MusicFormats[format] }

func OCRFormatSupported(format string) bool { return OCRFormats[format] }

func UpscaleFormatSupported(format string) bool { return UpscaleFormats[format] }

// OCRNeedsConfiguredBase reports formats whose registry entry intentionally has
// no base URL because the caller owns the endpoint (Azure resource, Vertex
// Model Garden deployment).
func OCRNeedsConfiguredBase(format string) bool {
	return format == "azure-di" || format == "vertex-deepseek"
}
