package quiz

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeQuestionsFile(t *testing.T, dir, name, content string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func Test_LoadQuestionsFile(t *testing.T) {
	dir := t.TempDir()

	tests := []struct {
		name    string
		content string
		want    []Question
	}{
		{
			name: "two questions",
			content: `questions:
  - prompt: "first color?"
    answer: "red"
    options: [blue, white, red]
  - prompt: "second color?"
    answer: "blue"
    options: [blue, white, red]
`,
			want: []Question{
				NewQuestion("first color?", "red", []string{"blue", "white", "red"}),
				NewQuestion("second color?", "blue", []string{"blue", "white", "red"}),
			},
		},
		{
			name: "comments and blank lines are ignored",
			content: `# A comment.

questions:
  # Another comment.
  - prompt: "answer to everything"
    answer: "42"
    options: ["41", "42", "43"]
`,
			want: []Question{NewQuestion("answer to everything", "42", []string{"41", "42", "43"})},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeQuestionsFile(t, dir, "questions.yaml", tt.content)

			got, err := LoadQuestionsFile(path)
			if err != nil {
				t.Fatalf("LoadQuestionsFile: %v", err)
			}

			if len(got) != len(tt.want) {
				t.Fatalf("got %d questions, want %d", len(got), len(tt.want))
			}
			for i := range got {
				if !reflect.DeepEqual(got[i], tt.want[i]) {
					t.Errorf("question %d = %+v, want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}

	t.Run("empty question list", func(t *testing.T) {
		path := writeQuestionsFile(t, dir, "empty.yaml", "questions: []\n")

		_, err := LoadQuestionsFile(path)
		if !errors.Is(err, ErrNoQuestions) {
			t.Fatalf("err = %v, want ErrNoQuestions", err)
		}
	})
}

func Test_LoadQuestionsFile_Errors(t *testing.T) {
	dir := t.TempDir()

	tests := []struct {
		name        string
		content     string
		wantMessage string // substring the error must contain
	}{
		{
			name:        "malformed YAML",
			content:     "questions:\n  - prompt: \"unclosed\n",
			wantMessage: "parse",
		},
		{
			name:        "unknown top-level key",
			content:     "quiz:\n  questions: []\n",
			wantMessage: "field quiz not found",
		},
		{
			name:        "typo'd question key",
			content:     "questions:\n  - promt: \"what?\"\n    answer: \"yes\"\n    options: [\"yes\", \"no\"]\n",
			wantMessage: "field promt not found",
		},
		{
			name:        "answer missing from options",
			content:     "questions:\n  - prompt: \"what?\"\n    answer: \"maybe\"\n    options: [\"yes\", \"no\"]\n",
			wantMessage: "not one of its options",
		},
		{
			name:        "no prompt",
			content:     "questions:\n  - prompt: \"\"\n    answer: \"yes\"\n    options: [\"yes\", \"no\"]\n",
			wantMessage: "has no prompt",
		},
		{
			// A second, valid document used to wrap a nil error and render as
			// "%!w(<nil>)"; the message must name the real problem instead.
			name:        "two documents",
			content:     "questions:\n  - prompt: \"a?\"\n    answer: \"y\"\n    options: [\"y\", \"n\"]\n---\nquestions: []\n",
			wantMessage: "more than one document",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeQuestionsFile(t, dir, "bad.yaml", tt.content)

			_, err := LoadQuestionsFile(path)
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			if !strings.Contains(err.Error(), tt.wantMessage) {
				t.Errorf("err = %q, want it to contain %q", err.Error(), tt.wantMessage)
			}
			if strings.Contains(err.Error(), "%!") {
				t.Errorf("err = %q contains a malformed format verb; the message is unreadable", err.Error())
			}
		})
	}

	t.Run("missing file", func(t *testing.T) {
		_, err := LoadQuestionsFile(filepath.Join(dir, "nope.yaml"))
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("err = %v, want it to wrap os.ErrNotExist", err)
		}
	})
}

func Test_DefaultQuestions(t *testing.T) {
	questions, err := DefaultQuestions()
	if err != nil {
		t.Fatalf("DefaultQuestions: %v", err)
	}
	if err := ValidateQuestions(questions); err != nil {
		t.Fatalf("embedded questions are invalid: %v", err)
	}

	want := []Question{
		NewQuestion("first color?", "red", []string{"blue", "white", "red"}),
		NewQuestion("second color?", "blue", []string{"blue", "white", "red"}),
	}
	if len(questions) != len(want) {
		t.Fatalf("got %d embedded questions, want %d", len(questions), len(want))
	}
	for i := range want {
		if !reflect.DeepEqual(questions[i], want[i]) {
			t.Errorf("embedded question %d = %+v, want %+v", i, questions[i], want[i])
		}
	}
}
