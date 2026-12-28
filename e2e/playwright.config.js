// Playwright configuration for the quiz browser tests. The webServer entry
// starts the real Go server on the port the specs use as baseURL; `go run`
// compiles once and reuses the build cache afterwards, so a plain
// "npm install && npm test" works with nothing else set up but Go and Node.

const path = require('node:path');

const repoRoot = path.join(__dirname, '..');

module.exports = require('@playwright/test').defineConfig({
  testDir: __dirname,

  // One worker keeps the runs deterministic: every test creates a quiz from
  // this machine's address, and the server rate-limits creations per address,
  // so parallel workers would race that limit for no speedup worth having.
  workers: 1,

  reporter: 'list',

  use: {
    baseURL: 'http://127.0.0.1:8083',
  },

  webServer: {
    command: 'go run ./cmd/quiz-server',
    cwd: repoRoot,
    url: 'http://127.0.0.1:8083',
    // Local runs may reuse a server already listening on the port; CI always
    // starts its own fresh one.
    reuseExistingServer: !process.env.CI,
    timeout: 60_000,
  },
});