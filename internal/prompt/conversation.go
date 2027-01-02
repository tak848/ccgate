package prompt

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/tak848/ccgate/internal/llm"
)

// ConversationEntry is one step of the session that led to the operation.
// Exactly one of User, UserAnswer, UserApprovedPlan, UserRejected and Tool
// is set. An entry without Tool counts as the user's words, so a target
// must fill it only with what the user really said.
type ConversationEntry struct {
	// User is a message the user typed.
	User string `json:"user,omitempty"`
	// UserAnswer is a question from the agent with the user's answer.
	UserAnswer string `json:"user_answer,omitempty"`
	// UserApprovedPlan is a plan the user approved.
	UserApprovedPlan string `json:"user_approved_plan,omitempty"`
	// UserRejected names a tool whose call the user refused. Input holds
	// the call and UserSaid what the user said about it.
	UserRejected string `json:"user_rejected,omitempty"`
	// Tool names a tool the agent called. Input holds the call.
	Tool string `json:"tool,omitempty"`

	Input    string `json:"input,omitempty"`
	UserSaid string `json:"user_said,omitempty"`
}

// section is one of the two lists the LLM gets. The agent can write
// anything into its calls, including a line that looks like a message
// from the user, so the two never share a list.
//
// A list that outgrows maxTokens is cut to keepTokens in one step. Cutting
// a little on every request would change its beginning each time, and no
// request could reuse what the provider cached for the one before.
type section struct {
	tag                   string
	maxTokens, keepTokens int
}

var (
	userMessages = section{tag: "user_messages", maxTokens: 32_000, keepTokens: 20_000}
	agentCalls   = section{tag: "agent_calls", maxTokens: 8_000, keepTokens: 4_000}
)

const (
	// chunkTokens is the size at which a block is complete. Complete blocks
	// stay the same as the session goes on, until the list is cut.
	chunkTokens = 2_000
	// maxUserTextTokens bounds one text from the user, such as a pasted
	// log. The middle is cut, because a request tends to be at either end.
	maxUserTextTokens = 4_000
	maxToolInputRunes = 300
	// maskedInputRunes is how much of a call is searched for credentials. It
	// is longer than what is kept, so that a credential at the cut is still
	// recognized.
	maskedInputRunes = 2 * maxToolInputRunes
)

type numberedEntry struct {
	n      int
	entry  ConversationEntry
	tokens int
}

// addConversation puts the two lists before the payload. The user's
// messages come first because they change less often: a new call then
// leaves everything before it cached.
func addConversation(p *llm.Prompt, entries []ConversationEntry) error {
	var said, calls []numberedEntry
	for i, e := range entries {
		e = cut(e)
		numbered := numberedEntry{n: i + 1, entry: e, tokens: e.estimateTokens()}
		if e.Tool == "" {
			said = append(said, numbered)
		} else {
			calls = append(calls, numbered)
		}
	}
	saidBlocks, err := userMessages.blocks(said, func(e ConversationEntry) {
		p.UserWords = append(p.UserWords, e.User, e.UserAnswer, e.UserApprovedPlan, e.UserSaid)
	})
	if err != nil {
		return err
	}
	saidBlocks[len(saidBlocks)-1].CacheBreakpoint = true
	callBlocks, err := agentCalls.blocks(calls, func(ConversationEntry) {})
	if err != nil {
		return err
	}
	p.Conversation = slices.Concat(saidBlocks, callBlocks)
	return nil
}

// blocks returns the list, without what does not fit, with a cache
// breakpoint after the last complete block. It calls seen with each entry
// as the LLM gets it.
func (s section) blocks(entries []numberedEntry, seen func(ConversationEntry)) ([]llm.Block, error) {
	var blocks []llm.Block
	var text strings.Builder
	text.WriteString("<" + s.tag + ">\n")
	tokens := 0
	for _, e := range s.trim(entries) {
		shown := mask(e.entry)
		seen(shown)
		line, err := render(e.n, shown)
		if err != nil {
			return nil, err
		}
		text.WriteString(line + "\n")
		tokens += e.tokens
		if tokens >= chunkTokens {
			blocks = append(blocks, llm.Block{Text: text.String()})
			text.Reset()
			tokens = 0
		}
	}
	if len(blocks) > 0 {
		blocks[len(blocks)-1].CacheBreakpoint = true
	}
	text.WriteString("</" + s.tag + ">\n")
	return append(blocks, llm.Block{Text: text.String()}), nil
}

// trim replays how the list grew, so that all requests of a session cut it
// at the same points. Older entries go first.
func (s section) trim(entries []numberedEntry) []numberedEntry {
	start, total := 0, 0
	for i, e := range entries {
		total += e.tokens
		if total <= s.maxTokens {
			continue
		}
		for ; total > s.keepTokens && start < i; start++ {
			total -= entries[start].tokens
		}
	}
	return entries[start:]
}

// cut shortens the texts of the entry. A call keeps more than the LLM gets,
// so that mask still recognizes a credential at the end.
func cut(e ConversationEntry) ConversationEntry {
	e.User, e.UserAnswer = cutMiddle(e.User), cutMiddle(e.UserAnswer)
	e.UserApprovedPlan, e.UserSaid = cutMiddle(e.UserApprovedPlan), cutMiddle(e.UserSaid)
	e.Input = cutEnd(e.Input, maskedInputRunes)
	return e
}

func mask(e ConversationEntry) ConversationEntry {
	e.User, e.UserAnswer = maskText(e.User), maskText(e.UserAnswer)
	e.UserApprovedPlan, e.UserSaid = maskText(e.UserApprovedPlan), maskText(e.UserSaid)
	e.Input = cutEnd(maskCall(e.Input), maxToolInputRunes)
	return e
}

// estimateTokens is about the size of the line that render makes.
func (e ConversationEntry) estimateTokens() int {
	const fieldNames = 10
	tokens := fieldNames + estimateTokens(cutEnd(e.Input, maxToolInputRunes))
	for _, s := range []string{e.User, e.UserAnswer, e.UserApprovedPlan, e.UserSaid} {
		tokens += estimateTokens(s)
	}
	return tokens
}

func render(n int, e ConversationEntry) (string, error) {
	line, err := json.Marshal(struct {
		N int `json:"n"`
		ConversationEntry
	}{n, e}, jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return "", fmt.Errorf("encode a conversation entry: %w", err)
	}
	return angleBracketEscaper.Replace(string(line)), nil
}

func cutEnd(s string, maxRunes int) string {
	if len(s) <= maxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i] + "..."
		}
		n++
	}
	return s
}

func cutMiddle(s string) string {
	if estimateTokens(s) <= maxUserTextTokens {
		return s
	}
	runes := []rune(s)
	head := runesWithin(runes, maxUserTextTokens/2)
	slices.Reverse(runes)
	tail := runesWithin(runes, maxUserTextTokens/2)
	slices.Reverse(runes)
	return fmt.Sprintf("%s\n[%d characters omitted]\n%s", string(runes[:head]), len(runes)-head-tail, string(runes[len(runes)-tail:]))
}

// runesWithin counts how many runes from the start stay within the tokens.
func runesWithin(runes []rune, tokens int) int {
	units := 0
	for i, r := range runes {
		units += tokenUnits(r)
		if units > tokens*unitsPerToken {
			return i
		}
	}
	return len(runes)
}

// unitsPerToken is how many ASCII characters make up about one token. Any
// other character counts as a whole token, which is close for Japanese.
// The estimate only decides where to cut, so it does not have to match a
// model's tokenizer.
const unitsPerToken = 3

func tokenUnits(r rune) int {
	if r < utf8.RuneSelf {
		return 1
	}
	return unitsPerToken
}

func estimateTokens(s string) int {
	units := 0
	for _, r := range s {
		units += tokenUnits(r)
	}
	return (units + unitsPerToken - 1) / unitsPerToken
}
