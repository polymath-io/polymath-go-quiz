package quiz

import "testing"

// FuzzParseQuestions feeds arbitrary bytes to the YAML questions loader. The
// loader must never panic, and anything it accepts has to still be a playable
// quiz, so a malformed file fails loudly instead of surfacing later as a
// broken server.
func FuzzParseQuestions(f *testing.F) {
	f.Add([]byte("questions:\n- prompt: first color?\n  answer: red\n  options: [blue, white, red]\n"))
	f.Add([]byte("questions: []\n"))
	f.Add([]byte("not yaml at all\x00\xff"))

	f.Fuzz(func(t *testing.T, data []byte) {
		questions, err := parseQuestions(data, "fuzz")
		if err != nil {
			return // rejecting bad input is the expected outcome; a panic fails the run
		}

		if len(questions) == 0 {
			t.Fatal("parseQuestions accepted an empty question set")
		}
		if err := ValidateQuestions(questions); err != nil {
			t.Fatalf("parseQuestions accepted invalid questions: %v", err)
		}
	})
}
