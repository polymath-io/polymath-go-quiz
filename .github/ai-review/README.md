# AI reviewers

Comment `@polyAI-1.reviewer` or `@polyAI-2.reviewer` on a pull request to ask for a
review. Add text to steer it, e.g. `@polyAI-1.reviewer check the error handling`.

Each finding is a comment on its line of code. Findings that fit no line of the diff are
in the review's text. A "Proposed fix" is only a suggestion: whoever resolves a finding,
person or agent, should first confirm that the problem is real.

After pushing fixes or replying to findings, mention the same reviewer again in the PR's
main conversation (a mention inside a line comment does nothing). It says which of its
earlier points are resolved or still open.

A reviewer also reads the other reviewers' findings and your replies, and reports only
what is new or what it disagrees with. For a review that ignores the others, write
`@polyAI-2.reviewer independent`. Reviewers mentioned in the same comment run at the
same time, so they don't see each other's review.

| Reviewer | Model | Actions secret |
| - | - | - |
| `polyAI-1` | Gemini 4 Hydrogen, then Gemini 3.6 Flash | `GEMINI_API_KEY` |
| `polyAI-2` | GLM 5.3, then Nemotron 3.5 Super (OpenRouter) | `OPENROUTER_API_KEY` |

Free models are often busy. A reviewer then uses its backup model, and the review's
heading names the model that wrote it. `"patient": true` keeps trying the first model
for up to `timeout` seconds (default 600) before that.

To add a model, add an entry to `reviewers.json` with `base_url`, `model` and
`key_secret`. Any OpenAI-style `/chat/completions` server works. Optional fields:
`backups`, `patient`, `instructions`, `max_diff_chars`, `max_parts`, `timeout`, `extra`.

Only the repo's owner, members and collaborators can trigger a review. The workflow
reads the diff through the API and never runs the PR's code. It only works once it is
on the default branch.
