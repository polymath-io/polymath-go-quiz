# AI reviewers

Comment `@polyAI-1.reviewer` on a pull request to ask for a review. The other reviewers in
the table below work the same way. Add text to steer it, e.g.
`@polyAI-1.reviewer check the error handling`.

Each finding is a comment on its line of code. Findings that fit no line of the diff are
in the review's text. A "Proposed fix" is only a suggestion: whoever resolves a finding,
person or agent, should first confirm that the problem is real.

After pushing fixes or replying to findings, mention the same reviewer again in the PR's
main conversation (a mention inside a line comment does nothing). It replies "Resolved" or
"Still open" under each of its line comments; closing the threads is up to you. The review's
last line counts what is open. "No open points" covers only that reviewer's own points.

A reviewer also reads the other reviewers' findings and your replies, and reports only
what is new or what it disagrees with. For a review that ignores the others, write
`@polyAI-2.reviewer independent`. Reviewers mentioned in the same comment run at the
same time, so they don't see each other's review.

| Reviewer | Model | Actions secret |
| - | - | - |
| `polyAI-1` | Gemini 4 Hydrogen, then Gemini 3.6 Flash | `GEMINI_API_KEY` |
| `polyAI-2` | GLM 5.3, then Nemotron 3.5 Super (OpenRouter) | `OPENROUTER_API_KEY` |
| `polyAI` | GitHub Copilot, which picks the model | `COPILOT_GITHUB_TOKEN` |

`polyAI` runs the Copilot command-line tool without any tools of its own, and uses the
AI credits of the token's owner. The token is a fine-grained one with only the account
permission "Copilot Requests". `auto_profile` is `efficiency` (cheapest), `balance` or
`intelligence` (best reviews, more credits). `max_ai_credits` (at least 30) is a soft limit per diff part.

Free models are often busy. A reviewer then uses its backup model, and the review's
heading names the model that wrote it. `backup_after` is how many seconds the first model
gets in total, with retries while it is busy. Out of quota (429), it is skipped at once.

To add a model, add an entry to `reviewers.json` with `base_url`, `model` and
`key_secret`. Any OpenAI-style `/chat/completions` server works. Optional fields:
`backups`, `backup_after`, `instructions`, `max_diff_chars`, `max_parts`, `timeout`, `extra`.

Only the repo's owner, members and collaborators can trigger a review. The workflow
reads the diff through the API and never runs the PR's code. It only works once it is
on the default branch.
