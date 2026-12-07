// Package transcribe turns a spoken answer recording into text. All speech-to-text
// access goes through Transcriber so tests and CI can use the deterministic Fake
// instead of calling a provider.
package transcribe

import (
	"context"
	"errors"

	"github.com/aangwijaya/talent-scout-server/internal/domain"
)

// Result is one transcription. DurationMS is the provider's estimate of the
// recording length and drives the per-session audio budget and its cost. Words
// are the provider's word timings and Confidence is its segment-length weighted
// transcript confidence; both feed the advisory fluency metrics.
type Result struct {
	Transcript string
	Language   string
	DurationMS int
	Words      []domain.TranscriptWord
	Confidence float64
}

// ErrUnavailable marks a provider or transport failure. The audio endpoint maps
// it to the retryable 502 transcription_unavailable response.
var ErrUnavailable = errors.New("transcription unavailable")

// LanguageEnglish is the ISO 639-1 code for the language interviews run in today.
const LanguageEnglish = "en"

// Options carries the per-interview hints the provider needs to hear an answer
// correctly. Language is an ISO 639-1 code (empty lets the provider detect it)
// and Vocabulary is the job's technical terms used to bias the decoder.
type Options struct {
	Language   string
	Vocabulary []string
}

// Transcriber is the interface the audio upload handler calls.
type Transcriber interface {
	Transcribe(ctx context.Context, audio []byte, contentType string) (Result, error)
}

// OptionsTranscriber is implemented by providers that can bias recognition with
// the interview language and the job's vocabulary. The handler uses it when the
// configured provider supports the hints and falls back to Transcriber otherwise.
type OptionsTranscriber interface {
	Transcriber
	TranscribeWithOptions(ctx context.Context, audio []byte, contentType string, opts Options) (Result, error)
}
