package graphquality

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
)

// rankedGraph holds sixteen functions, one per file, whose rank for a question
// about "alpha" is their number: f1 repeats the word sixteen times, f16 once.
func rankedGraph() Graph {
	var graph Graph
	for rank := 1; rank <= 16; rank++ {
		path := fmt.Sprintf("p%d.go", rank)
		name := strings.TrimSuffix(strings.Repeat("alpha_", 17-rank), "_")
		graph.Nodes = append(graph.Nodes, Node{ID: path + "#" + name, Name: name, Kind: "function", Path: path, Span: "L1-L3", Origin: "ast"})
	}
	return graph
}

func rankedSymbol(rank int) string {
	return fmt.Sprintf("p%d.go::%s", rank, strings.TrimSuffix(strings.Repeat("alpha_", 17-rank), "_"))
}

func TestEvaluateRetrievalScoresRanks(t *testing.T) {
	report, err := EvaluateRetrieval(rankedGraph(), nil, QuestionSet{Version: 1, Questions: []Question{
		{Question: "alpha", Group: "tuning", Accepted: []string{rankedSymbol(1)}},
		{Question: "alpha zebra", Group: "tuning", Accepted: []string{rankedSymbol(9), rankedSymbol(3)}},
		{Question: "alpha yak", Group: "tuning", Accepted: []string{rankedSymbol(9)}},
		{Question: "alpha xenon", Group: "tuning", Accepted: []string{rankedSymbol(16)}},
		{Question: "alpha walrus", Group: "held-out", Accepted: []string{rankedSymbol(1)}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Groups) != 2 {
		t.Fatalf("groups = %+v, want tuning and held-out", report.Groups)
	}
	tuning := report.Groups[0]
	if tuning.Group != "tuning" || tuning.Questions != 4 || tuning.Top1 != 0.25 || tuning.Top5 != 0.5 || tuning.Top15 != 0.75 {
		t.Errorf("tuning = %+v, want 4 questions with 0.25, 0.5 and 0.75 in the first 1, 5 and 15", tuning)
	}
	if want := 0.3611; math.Abs(tuning.MRR-want) > 1e-9 {
		t.Errorf("tuning MRR = %v, want %v", tuning.MRR, want)
	}
	if held := report.Groups[1]; held.Group != "held-out" || held.Questions != 1 || held.Top1 != 1 || held.MRR != 1 {
		t.Errorf("held-out = %+v, want one question found first", held)
	}
	if len(report.Misses) != 2 || report.Misses[0].Question != "alpha yak" || report.Misses[0].Rank == nil || *report.Misses[0].Rank != 9 ||
		report.Misses[1].Question != "alpha xenon" || report.Misses[1].Rank != nil {
		t.Errorf("misses = %+v, want yak at 9 and xenon not found", report.Misses)
	}

	human := report.Human()
	for _, want := range []string{
		"tuning: 4 questions, top 1 25.00%, top 5 50.00%, top 15 75.00%, MRR 0.3611",
		"held-out: 1 questions, top 1 100.00%, top 5 100.00%, top 15 100.00%, MRR 1.0000",
		"alpha yak — rank 9", "alpha xenon — not found",
	} {
		if !strings.Contains(human, want) {
			t.Errorf("Human() lacks %q:\n%s", want, human)
		}
	}
	data, err := json.Marshal(report)
	if err != nil || !strings.Contains(string(data), `{"question":"alpha xenon","group":"tuning","rank":null}`) {
		t.Errorf("JSON = %s, error = %v; want a null rank for the question not found", data, err)
	}
}

func TestEvaluateRetrievalRejectsStaleAnswer(t *testing.T) {
	_, err := EvaluateRetrieval(rankedGraph(), nil, QuestionSet{Version: 1, Questions: []Question{
		{Question: "alpha", Group: "tuning", Accepted: []string{rankedSymbol(1), "p1.go::gone"}},
	}})
	if err == nil || !strings.Contains(err.Error(), `"alpha"`) || !strings.Contains(err.Error(), "p1.go::gone") {
		t.Errorf("error = %v, want the question and the missing symbol named", err)
	}
}

func TestDecodeQuestionsRejectsInvalidSets(t *testing.T) {
	valid := `{"question":"a","group":"tuning","accepted":["a.go::A"]}`
	for _, test := range []struct{ name, input, want string }{
		{"valid", `{"version":1,"questions":[` + valid + `]}`, ""},
		{"no accepted symbol", `{"version":1,"questions":[{"question":"b","group":"tuning","accepted":[]}]}`, `"b" has no accepted symbol`},
		{"unknown group", `{"version":1,"questions":[{"question":"b","group":"dev","accepted":["a.go::A"]}]}`, `"b" has unknown group "dev"`},
		{"repeated question", `{"version":1,"questions":[` + valid + `,` + valid + `]}`, `"a" is repeated`},
		{"empty question", `{"version":1,"questions":[{"question":" ","group":"tuning","accepted":["a.go::A"]}]}`, "question 1 is empty"},
		{"no questions", `{"version":1,"questions":[]}`, "no questions"},
		{"other version", `{"version":2,"questions":[` + valid + `]}`, "version 2"},
		{"unknown field", `{"version":1,"question":[]}`, "unknown field"},
		{"trailing data", `{"version":1,"questions":[` + valid + `]} {}`, "trailing data"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeQuestions(strings.NewReader(test.input))
			if test.want == "" {
				if err != nil {
					t.Errorf("error = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("error = %v, want one containing %q", err, test.want)
			}
		})
	}
}
