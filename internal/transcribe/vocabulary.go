package transcribe

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/aangwijaya/talent-scout-server/internal/domain"
)

const (
	// whisperPromptTokenLimit is Whisper's 224-token prompt window.
	whisperPromptTokenLimit = 224
	// promptTokenBudget leaves headroom because the Go-side estimate below only
	// approximates Whisper's byte-level BPE tokenizer.
	promptTokenBudget = 200
)

// candidateWord keeps the spellings that matter for technical terms: inner
// capitals (SvelteKit, searchParams), versions and dotted names (Node.js,
// OAuth 2.0) and digits (PostgreSQL 16).
var candidateWord = regexp.MustCompile(`[A-Za-z0-9]+(?:[.+#][A-Za-z0-9]+)*`)

// knownTech maps a lowercased term to the spelling we want to send. Terms of
// one or two characters only match their canonical spelling so an ordinary word
// like "go" in a description does not become the Go language.
var knownTech = func() map[string]string {
	names := []string{
		"Svelte", "SvelteKit", "React", "Vue", "Angular", "Next.js", "Nuxt",
		"Node", "Node.js", "Deno", "Bun", "TypeScript", "JavaScript", "Python",
		"Django", "Flask", "FastAPI", "Go", "Golang", "Rust", "Java", "Kotlin",
		"Swift", "Scala", "Ruby", "Rails", "PHP", "Laravel", "PostgreSQL",
		"Postgres", "MySQL", "SQLite", "MongoDB", "Redis", "Kafka", "RabbitMQ",
		"Elasticsearch", "GraphQL", "gRPC", "Docker", "Kubernetes", "AWS", "GCP",
		"Azure", "Terraform", "Ansible", "Nginx", "Linux", "Git", "GitHub",
		"GitLab", "OAuth", "JWT", "HTML", "CSS", "Tailwind", "Webpack", "Vite",
		"Esbuild", "Jest", "Vitest", "Playwright", "Cypress", "Supabase",
		"Firebase", "Vercel", "OpenTelemetry", "Prometheus", "Grafana",
		"WebAssembly", "WASM", "npm", "pnpm",
	}
	terms := make(map[string]string, len(names))
	for _, name := range names {
		terms[strings.ToLower(name)] = name
	}
	return terms
}()

// JobVocabulary returns the distinct technical terms from a job's title,
// rubric labels and description, in that order. Title and rubric labels come
// first so the most important terms survive the prompt cap even when the
// description is very long.
func JobVocabulary(job domain.Job) []string {
	seen := make(map[string]struct{})
	terms := make([]string, 0, 16)
	add := func(text string) {
		for _, word := range candidateWord.FindAllString(text, -1) {
			if !isTechnicalTerm(word) {
				continue
			}
			key := strings.ToLower(word)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			terms = append(terms, word)
		}
	}

	add(job.Title)
	for _, criterion := range job.Rubric {
		add(criterion.Label)
	}
	add(job.Description)
	return terms
}

func isTechnicalTerm(word string) bool {
	if canonical, ok := knownTech[strings.ToLower(word)]; ok {
		return len(canonical) > 2 || word == canonical
	}
	if len(word) < 2 {
		return false
	}
	for i, r := range word {
		if r == '.' || r == '+' || r == '#' || unicode.IsDigit(r) {
			return true
		}
		if i > 0 && unicode.IsUpper(r) {
			return true
		}
	}
	return false
}

// transcriptionPrompt keeps the disfluency prefix and adds as many job terms
// as fit under the prompt budget.
func transcriptionPrompt(vocabulary []string) string {
	prompt := disfluencyPrompt
	for _, term := range vocabulary {
		term = strings.TrimSpace(term)
		if term == "" {
			continue
		}
		candidate := prompt + " " + term
		if estimatePromptTokens(candidate) > promptTokenBudget {
			continue
		}
		prompt = candidate
	}
	return prompt
}

// estimatePromptTokens approximates Whisper's byte-level BPE token count. It is
// deliberately conservative: camelCase, digit and punctuation boundaries start a
// new token and runs of lowercase letters are counted in four-character pieces.
func estimatePromptTokens(text string) int {
	tokens := 0
	for _, word := range strings.Fields(text) {
		tokens += estimateWordTokens(word)
	}
	return tokens
}

func estimateWordTokens(word string) int {
	tokens := 0
	lower := 0
	flush := func() {
		tokens += (lower + 3) / 4
		lower = 0
	}
	for i, r := range word {
		switch {
		case unicode.IsLower(r):
			lower++
		case i == 0 && unicode.IsUpper(r):
			lower++
		default:
			flush()
			tokens++
		}
	}
	flush()
	if tokens == 0 {
		tokens = 1
	}
	return tokens
}
