package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"llmesh/pkg/types"
	"llmesh/router/internal/behaviour"
)

// maxCorrected is the longest rejected answer shown back to the model.
const maxCorrected = 16 << 10

// AliasRules supplies what each alias does to its requests, nil for one that
// only chooses a model. Satisfied by *admin.State.
type AliasRules interface {
	AliasRules(alias string) (*behaviour.Rules, error)
}

// checker holds an answer back until it is whole, and passes it on only if it
// follows the alias's format. Until then the handler sees empty chunks, so it
// still knows that the worker is alive. An answer that does not follow it is
// asked for again.
type checker struct {
	h     *Handler
	req   *types.InferenceRequest
	rules *behaviour.Rules
	// push queues req again, with these messages, on one of these models (nil
	// = those it had).
	push func(messages []types.Message, models []string)
	// others lists the models that could serve req besides the given one.
	others func(model string) []string

	messages  []types.Message // as first sent
	tries     int
	text      strings.Builder
	reasoning strings.Builder
	got       partialAnswer
}

func (c *checker) reset() {
	c.text.Reset()
	c.reasoning.Reset()
	c.got = partialAnswer{}
}

// receive takes the next chunk and returns the one to handle in its place. next
// is where the chunks after it come from, if that has changed.
func (c *checker) receive(chunk types.ChunkMsg) (out types.ChunkMsg, next <-chan *types.ChunkMsg) {
	if chunk.Requeued {
		c.reset()
		return chunk, nil
	}
	if chunk.Done && chunk.Error != "" {
		return chunk, nil
	}
	c.got.add(chunk)
	c.text.WriteString(chunk.Delta)
	c.reasoning.WriteString(chunk.ReasoningDelta)
	if !chunk.Done {
		return types.ChunkMsg{Type: chunk.Type, RequestID: chunk.RequestID, Model: chunk.Model}, nil
	}

	answer := c.text.String()
	good, err := c.rules.Verify(answer)
	if err == nil {
		chunk.Delta, chunk.ReasoningDelta, chunk.ToolCallsDelta = good, c.reasoning.String(), nil
		return chunk, nil
	}

	// The tokens were spent all the same.
	c.h.recordDone(c.req, chunk, c.got)
	served := c.got.model
	c.reset()
	c.tries++
	cut := chunk.FinishReason == "length"
	again := !cut && c.tries <= c.rules.Retries
	apiLogger().Warn("api: answer does not follow the alias's format", "request_id", c.req.ID, "model", c.req.Model, "served_by", served, "try", c.tries, "again", again, "reason", err.Error())
	if !again {
		why := err.Error()
		if cut {
			why = "it reached the length limit before it was complete"
		}
		return types.ChunkMsg{Type: chunk.Type, RequestID: chunk.RequestID, Model: served, Done: true, ErrorStatus: http.StatusBadGateway,
			Error: fmt.Sprintf("the answer does not follow the format set for %q: %s", c.req.Model, why)}, nil
	}

	// A new ID keeps this run apart from what the worker and the hub are still
	// clearing up under the old one.
	c.h.Correlation.Delete(c.req.ID)
	old := c.req.ID
	c.req.ID = uuid.New().String()
	next = c.h.Correlation.Create(c.req.ID)
	apiLogger().Info("api: asking again", "request_id", c.req.ID, "previous_request_id", old)

	msgs := c.messages
	if answer = strings.TrimSpace(answer); answer != "" && len(answer) <= maxCorrected {
		was, _ := json.Marshal(answer)
		fix, _ := json.Marshal("That reply was not accepted: " + err.Error() + ". Reply again with only the corrected JSON.")
		msgs = append(slices.Clone(msgs), types.Message{Role: "assistant", Content: was}, types.Message{Role: "user", Content: fix})
	}
	// Another of the alias's models is likelier to get it right than the one
	// that has just got it wrong.
	c.push(msgs, c.others(served))
	return RequeuedChunk(c.req.ID), next
}
