package quiz

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"go.yaml.in/yaml/v4"
)

// questionsFile is the on-disk shape of a questions file. It holds exactly one
// top-level key, so a stray field is rejected instead of silently ignored.
type questionsFile struct {
	Questions []questionEntry `yaml:"questions"`
}

// questionEntry mirrors Question with the YAML keys a hand-edited file uses.
type questionEntry struct {
	Prompt  string   `yaml:"prompt"`
	Answer  string   `yaml:"answer"`
	Options []string `yaml:"options"`
}

// defaultQuestionsFS holds the questions compiled into the binary, so a plain
// run works without any file on disk.
//
//go:embed questions.yaml
var defaultQuestionsFS embed.FS

// LoadQuestionsFile reads questions from path and validates them. A missing or
// unreadable file, malformed YAML, or an unplayable question set is reported as
// an error naming the file.
func LoadQuestionsFile(path string) ([]Question, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read questions file: %w", err)
	}

	questions, err := parseQuestions(data, path)
	if err != nil {
		return nil, err
	}

	return questions, nil
}

// DefaultQuestions returns the questions embedded in the binary, validated.
func DefaultQuestions() ([]Question, error) {
	data, err := defaultQuestionsFS.ReadFile("questions.yaml")
	if err != nil {
		// The file is compiled in, so this means a broken build, not bad input.
		return nil, fmt.Errorf("read embedded questions: %w", err)
	}

	return parseQuestions(data, "embedded questions")
}

func parseQuestions(data []byte, source string) ([]Question, error) {
	var file questionsFile

	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true) // a typo'd key should fail, not be ignored

	if err := decoder.Decode(&file); err != nil {
		return nil, fmt.Errorf("parse %s: %w", source, err)
	}

	// A second document or trailing content means the file was edited halfway.
	// Decode returns nil when it reads another valid document, so check for that
	// case explicitly: wrapping a nil error would render as "%!w(<nil>)" and say
	// nothing about what is actually wrong with the file.
	if err := decoder.Decode(&questionsFile{}); err == nil {
		return nil, fmt.Errorf("parse %s: more than one document; keep exactly one questions list", source)
	} else if !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse %s: unexpected trailing content: %w", source, err)
	}

	questions := make([]Question, 0, len(file.Questions))
	for _, entry := range file.Questions {
		questions = append(questions, NewQuestion(entry.Prompt, entry.Answer, entry.Options))
	}

	if err := ValidateQuestions(questions); err != nil {
		return nil, fmt.Errorf("parse %s: %w", source, err)
	}

	return questions, nil
}
