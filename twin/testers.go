package twin

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/parallel-preview/parallelpreview/server/ai"
	"github.com/parallel-preview/parallelpreview/server/lang"
)

// testers.go — the AI testers: several different people made up from what the product is for, each using the version
// with a different vision model, each a Test of their own.

// TesterModels are the vision models AI testers take in turn (tester n uses TesterModels[n%len]). Cheaper ones tap
// through and report nothing, even where these two find five things.
var TesterModels = []string{"claude-haiku-5-5", "gpt-6.1-terra"}

const (
	// TesterAction names the AI testers' model calls.
	TesterAction = "parallelpreview_ai_tester"
	// PersonaModel makes up the people and compares findings.
	PersonaModel = "claude-haiku-5-5"
)

// Persona is one AI tester: who they are, what they want done, which model sees for them.
type Persona struct {
	Title string `json:"title"`
	Who   string `json:"who"`
	Goal  string `json:"goal"`
	Model string `json:"model"`
}

const peopleSystem = `You plan a usability test. From what the product is for, make %d different people who would really use it: different ages, jobs, habits and goals, as varied as its real users. For each write who they are and what they want to get done with the product in one sitting, as they would put it. Do not mention testing.
Write in %s. Answer with JSON only: {"people":[{"title":"a short name with a role, like \"上班族小美\"","who":"one or two sentences: who they are, how they use phones and apps","goal":"one sentence: what they want to get done"}]}`

const peopleSchema = `{"type":"object","properties":{"people":{"type":"array","items":{"type":"object","properties":{"title":{"type":"string"},"who":{"type":"string"},"goal":{"type":"string"}},"required":["title","who","goal"],"additionalProperties":false}}},"required":["people"],"additionalProperties":false}`

// People makes up n new AI testers for a product. have is how many it already has (models keep taking turns).
func People(ctx context.Context, client ai.Client, member, language, goal, what string, have, n int) ([]Persona, error) {
	res, err := client.Prompt(ctx, member, ai.Request{
		SystemPrompt: fmt.Sprintf(peopleSystem, n, lang.Name(language)),
		Prompt:       fmt.Sprintf("What the product is for:\n%s\n\nWhat this version offers:\n%s", goal, what),
		Action:       TesterAction, Model: PersonaModel, Temperature: 0.9, MaxTokens: 1500, Schema: json.RawMessage(peopleSchema),
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		People []Persona `json:"people"`
	}
	if jsonObject(res.Content, &out) != nil || len(out.People) == 0 {
		return nil, fmt.Errorf("persona answer is not JSON: %.200s", res.Content)
	}
	if len(out.People) > n {
		out.People = out.People[:n]
	}
	for i := range out.People {
		out.People[i].Model = TesterModels[(have+i)%len(TesterModels)]
	}
	return out.People, nil
}

// MicNote goes after a Brief when the screen's browser has a fake microphone (screen.Options.MicDir). The tester sees
// it while using the version and when writing its points: the sound the product picks up is not its own voice, a level
// that moves and a transcript with words are what working looks like.
const MicNote = `When the product uses the microphone, it picks up a recorded voice saying a short test sentence over and over. You cannot choose its words and you cannot hear any sound yourself: go by what the screen shows.`

// TesterPrompt is an AI tester's Who and Brief for a Test.
func TesterPrompt(p Persona) (who, brief string) {
	return fmt.Sprintf("Who you are: %s\n%s", p.Title, p.Who),
		fmt.Sprintf("What you want to get done: %s\nSomeone sent you a link to this product and you just opened it.", p.Goal)
}

const repeatSystem = `You compare usability findings. Earlier findings were already sent to the team that builds the product; new findings come from testing the next version.
Say which new findings describe the same problem as an earlier one (the team said it was fixed but it is still there). Answer with JSON only: {"repeated":[numbers of the new findings]}.`

const repeatSchema = `{"type":"object","properties":{"repeated":{"type":"array","items":{"type":"integer"}}},"required":["repeated"],"additionalProperties":false}`

// Fresh returns the indexes of the new findings that are not the same problem as one sent earlier. When the
// answer cannot be read, every new finding counts as fresh.
func Fresh(ctx context.Context, client ai.Client, member string, earlier, now []string) ([]int, error) {
	all := make([]int, len(now))
	for i := range now {
		all[i] = i
	}
	if len(earlier) == 0 || len(now) == 0 {
		return all, nil
	}
	b := "Earlier findings:\n"
	for _, f := range earlier {
		b += "- " + f + "\n"
	}
	b += "\nNew findings:\n"
	for i, f := range now {
		b += fmt.Sprintf("%d. %s\n", i+1, f)
	}
	res, err := client.Prompt(ctx, member, ai.Request{SystemPrompt: repeatSystem, Prompt: b, Action: TesterAction, Model: PersonaModel, Temperature: 0, MaxTokens: 300, Schema: json.RawMessage(repeatSchema)})
	if err != nil {
		return nil, err
	}
	var out struct {
		Repeated []int `json:"repeated"`
	}
	if jsonObject(res.Content, &out) != nil {
		return all, nil
	}
	repeated := map[int]bool{}
	for _, n := range out.Repeated {
		repeated[n] = true
	}
	var fresh []int
	for i := range now {
		if !repeated[i+1] {
			fresh = append(fresh, i)
		}
	}
	return fresh, nil
}
