package graphquality

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"slices"
	"strings"

	graphmodel "github.com/h0rn3t/Graft/internal/graph"
)

// retrievalDepth is how many ranked hits a question is judged on.
const retrievalDepth = 15

// questionGroups are the groups a question may belong to, in report order.
// Ranking is tuned on the first and only checked on the second.
var questionGroups = []string{"tuning", "held-out"}

// QuestionSet is a reviewed set of questions about one repository.
type QuestionSet struct {
	Version int `json:"version"`
	// Repository and Revision name the source the answers were reviewed on.
	Repository string     `json:"repository"`
	Revision   string     `json:"revision"`
	Questions  []Question `json:"questions"`
}

// Question is a plain-language question and the symbols that answer it.
type Question struct {
	Question string `json:"question"`
	Group    string `json:"group"`
	// Accepted lists right answers as path::name, a method as path::Owner.name.
	Accepted []string `json:"accepted"`
}

// RetrievalReport scores ranked retrieval on a question set.
type RetrievalReport struct {
	Groups []RetrievalGroup `json:"groups"`
	Misses []RetrievalMiss  `json:"misses"`
}

// RetrievalGroup holds the share of a group's questions with an accepted
// symbol in the first 1, 5 and 15 hits, and their mean reciprocal rank.
type RetrievalGroup struct {
	Group     string  `json:"group"`
	Questions int     `json:"questions"`
	Top1      float64 `json:"top1"`
	Top5      float64 `json:"top5"`
	Top15     float64 `json:"top15"`
	MRR       float64 `json:"mrr"`
}

// RetrievalMiss is a question with no accepted symbol in the first 5 hits.
// Rank is nil when none was in the first 15 either.
type RetrievalMiss struct {
	Question string `json:"question"`
	Group    string `json:"group"`
	Rank     *int   `json:"rank"`
}

// DecodeQuestions reads and validates a question set.
func DecodeQuestions(reader io.Reader) (QuestionSet, error) {
	var set QuestionSet
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&set); err != nil {
		return QuestionSet{}, fmt.Errorf("decode questions: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return QuestionSet{}, fmt.Errorf("question set contains trailing data")
	}
	if set.Version != 1 {
		return QuestionSet{}, fmt.Errorf("unsupported question set version %d", set.Version)
	}
	if len(set.Questions) == 0 {
		return QuestionSet{}, fmt.Errorf("question set has no questions")
	}
	seen := make(map[string]bool, len(set.Questions))
	for i, question := range set.Questions {
		switch {
		case strings.TrimSpace(question.Question) == "":
			return QuestionSet{}, fmt.Errorf("question %d is empty", i+1)
		case seen[question.Question]:
			return QuestionSet{}, fmt.Errorf("question %q is repeated", question.Question)
		case !slices.Contains(questionGroups, question.Group):
			return QuestionSet{}, fmt.Errorf("question %q has unknown group %q", question.Question, question.Group)
		case len(question.Accepted) == 0:
			return QuestionSet{}, fmt.Errorf("question %q has no accepted symbol", question.Question)
		}
		seen[question.Question] = true
	}
	return set, nil
}

// LoadAskIndex reads the ranking index stored beside the graph at path, or
// returns nil when there is none.
func LoadAskIndex(path string) *graphmodel.AskIndex {
	return graphmodel.ReadAskIndex(filepath.Join(filepath.Dir(filepath.Dir(path)), ".cache", "ask-index.json"))
}

// EvaluateRetrieval asks every question as `graft ask` does and scores the rank
// of its first accepted symbol. An accepted symbol the graph lacks is an error:
// a renamed function must not look like a ranking regression.
func EvaluateRetrieval(graph Graph, index *graphmodel.AskIndex, set QuestionSet) (RetrievalReport, error) {
	nodes := make(map[string]Node, len(graph.Nodes))
	for _, node := range graph.Nodes {
		if path, name, ok := strings.Cut(node.ID, "#"); ok {
			nodes[path+"::"+name] = node
		}
	}
	answers := make([]map[string]bool, len(set.Questions))
	for i, question := range set.Questions {
		answers[i] = make(map[string]bool, len(question.Accepted))
		for _, symbol := range question.Accepted {
			node, ok := nodes[symbol]
			if !ok {
				return RetrievalReport{}, fmt.Errorf("question %q: accepted symbol %s is not in the graph", question.Question, symbol)
			}
			answers[i][node.Name+"\x00"+node.Path+":"+node.Span] = true
		}
	}

	ranks := make([]int, len(set.Questions))
	for i, question := range set.Questions {
		result, err := graphmodel.Ask(graph, question.Question, graphmodel.AskOptions{Limit: new(float64(retrievalDepth)), Index: index})
		if err != nil {
			return RetrievalReport{}, fmt.Errorf("question %q: %w", question.Question, err)
		}
		ranks[i] = 1 + slices.IndexFunc(result.Hits, func(hit graphmodel.AskHit) bool {
			name, _, _ := strings.Cut(hit.Title, " · ")
			return answers[i][name+"\x00"+hit.Pointer]
		})
	}

	report := RetrievalReport{Misses: make([]RetrievalMiss, 0)}
	for _, group := range questionGroups {
		score := RetrievalGroup{Group: group}
		for i, question := range set.Questions {
			if question.Group != group {
				continue
			}
			score.Questions++
			rank := ranks[i]
			if rank == 0 {
				report.Misses = append(report.Misses, RetrievalMiss{Question: question.Question, Group: group})
				continue
			}
			score.MRR += 1 / float64(rank)
			score.Top15++
			if rank == 1 {
				score.Top1++
			}
			if rank <= 5 {
				score.Top5++
			} else {
				report.Misses = append(report.Misses, RetrievalMiss{Question: question.Question, Group: group, Rank: &rank})
			}
		}
		if score.Questions == 0 {
			continue
		}
		for _, value := range []*float64{&score.Top1, &score.Top5, &score.Top15, &score.MRR} {
			*value = math.Round(*value/float64(score.Questions)*1e4) / 1e4
		}
		report.Groups = append(report.Groups, score)
	}
	return report, nil
}

// Human renders the report as text.
func (report RetrievalReport) Human() string {
	var out strings.Builder
	for _, group := range report.Groups {
		fmt.Fprintf(&out, "%s: %d questions, top 1 %.2f%%, top 5 %.2f%%, top 15 %.2f%%, MRR %.4f\n",
			group.Group, group.Questions, group.Top1*100, group.Top5*100, group.Top15*100, group.MRR)
	}
	if len(report.Misses) > 0 {
		out.WriteString("not in the first 5:\n")
	}
	for _, miss := range report.Misses {
		rank := "not found"
		if miss.Rank != nil {
			rank = fmt.Sprintf("rank %d", *miss.Rank)
		}
		fmt.Fprintf(&out, "  [%s] %s — %s\n", miss.Group, miss.Question, rank)
	}
	return out.String()
}
