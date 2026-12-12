package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Barry, the AI analyst (PUL-78). Infomaniak bills by token, so pulse_barry_tokens_total is the cost meter: 1
// credit is about 1 token (measured 10-11-2026).
var (
	// BarryQuestions counts questions by how they ended: answered, limit (ran out of calls or budget), cut_off (a
	// reply hit its token cap while reasoning), error (the model could not be reached; the question was given back)
	// allowance (refused: the team had asked all its questions for the month) and off_topic (the scope check declined
	// it: not about the site or Pulse; given back, 02-12-2026).
	BarryQuestions = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_barry_questions_total",
		Help: "Questions asked of Barry, by how they ended",
	}, []string{"outcome"})

	// BarryToolCalls counts the tools Barry ran, by tool and result (ok, error).
	BarryToolCalls = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_barry_tool_calls_total",
		Help: "Tool calls Barry made, by tool and result",
	}, []string{"tool", "result"})

	// BarryTokens counts tokens by kind: prompt and completion are billed; cached (prompt tokens Infomaniak's cache
	// reused) and reasoning (completion tokens spent before writing) are parts of those two.
	BarryTokens = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_barry_tokens_total",
		Help: "Tokens Barry's questions used, by kind",
	}, []string{"kind"})

	// BarryQuestionSeconds is how long a question took, from the first model call to the answer.
	BarryQuestionSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name: "pulse_barry_question_seconds",
		Help: "Time to answer a question to Barry",
		// * Up to the question's 150 s: a model that reasons answers in 10 to 20 s (round 7).
		Buckets: []float64{1, 2, 4, 6, 8, 12, 16, 20, 25, 30, 45, 60, 90, 120, 150},
	})

	// BarryFollowUps counts the follow-up calls after an answer (round 7) by how they ended: written (at least one
	// question), none (the model wrote nothing usable) and error (the call failed or ran out of time). The answer is
	// shown either way.
	BarryFollowUps = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_barry_follow_ups_total",
		Help: "Follow-up question calls after Barry's answers, by how they ended",
	}, []string{"outcome"})

	// BarryUngroundedNumbers counts numbers in answers that no tool returned. Arithmetic on returned figures lands
	// here too, so it is a trend to watch, not an error count.
	BarryUngroundedNumbers = promauto.NewCounter(prometheus.CounterOpts{
		Name: "pulse_barry_ungrounded_numbers_total",
		Help: "Numbers in Barry's answers that no tool returned",
	})

	// BarryWebSearches counts the web lookup's searches through Staan (plan §4c) by outcome: ok, refused (Staan
	// refused the key: a configuration fault, never the model's), busy (still rate limited after the one retry),
	// timeout and error. Staan bills each one (EUR 0.004 at its AI tier, the first 1,000 a month free).
	BarryWebSearches = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_barry_web_searches_total",
		Help: "Web searches Barry made through Staan, by outcome",
	}, []string{"outcome"})

	// BarryWebSearchSeconds is how long a web search took, its retry included. Staan fetches each result's page for
	// the passages, so 1 to 4 s is normal and the client gives up at 10 s.
	BarryWebSearchSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "pulse_barry_web_search_seconds",
		Help:    "Time a web search through Staan took",
		Buckets: []float64{0.25, 0.5, 1, 2, 3, 4, 5, 6, 8, 10, 12},
	})

	// BarryMemories counts what Barry's save_memory calls came to (memories, 14-11-2026), by outcome: saved (memories
	// on), offered (undecided: the person is asked to turn them on), duplicate (the site already keeps it), full (the
	// site keeps the most memories allowed), ungrounded (not what the person said: refused, so a lookup's text can
	// never become a memory), invalid (empty or too long), repeated (a second save in one question) and error.
	// BarryScopeChecks counts the scope check before each question (02-12-2026) by result: on (about the site or
	// Pulse: answered), off (declined with the fixed sentence) and error (the call failed or timed out: the question
	// was let through, so a run of errors means the check is not working).
	BarryScopeChecks = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_barry_scope_checks_total",
		Help: "Scope checks before Barry's questions, by result",
	}, []string{"result"})
	BarryMemories = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pulse_barry_memories_total",
		Help: "Barry's save_memory calls, by outcome",
	}, []string{"outcome"})
)

func init() {
	for _, outcome := range []string{"answered", "limit", "cut_off", "error", "allowance", "off_topic"} {
		BarryQuestions.WithLabelValues(outcome).Add(0)
	}
	for _, kind := range []string{"prompt", "completion", "cached", "reasoning"} {
		BarryTokens.WithLabelValues(kind).Add(0)
	}
	for _, outcome := range []string{"written", "none", "error"} {
		BarryFollowUps.WithLabelValues(outcome).Add(0)
	}
	for _, result := range []string{"on", "off", "error"} {
		BarryScopeChecks.WithLabelValues(result).Add(0)
	}
	for _, outcome := range []string{"ok", "refused", "busy", "timeout", "error"} {
		BarryWebSearches.WithLabelValues(outcome).Add(0)
	}
	for _, outcome := range []string{"saved", "offered", "duplicate", "full", "ungrounded", "invalid", "repeated", "error"} {
		BarryMemories.WithLabelValues(outcome).Add(0)
	}
}
