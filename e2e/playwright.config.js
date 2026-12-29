// Playwright configuration for the quiz browser tests. The webServer entry
// starts the real Go server on a fresh ephemeral port chosen at config load,
// and the specs use that same port as their baseURL; `go run` reuses the build
// cache afterwards, so a plain "npm install && npm test" works with nothing
// else set up but Go and Node.
//
// Nothing is reused between runs, on purpose. A server left running from an
// earlier session keeps whatever state it accumulated: quizzes live in its
// store until they expire or are finished, so repeated local runs pile up
// unfinished ones for this machine's address — and the store only drops
// expired or finished quizzes when making room. Once enough have piled up,
// new creations start failing (the failure shows on the fourth consecutive run
// against a reused server, because that is where the per-address allowance of
// ten runs out). A fresh port per run also keeps any dev server someone may be
// running on the usual 8083 out of the way entirely.

const { spawnSync } = require('node:child_process');
const path = require('node:path');

// Name of the env var that carries this run's port between processes.
const PORT_ENV = 'QUIZ_E2E_PORT';

const repoRoot = path.join(__dirname, '..');

// freePort reserves an unused TCP port and hands it back synchronously, so the
// config can pick one before Playwright reads baseURL. The child process exits
// as soon as the port is released; the tiny gap between release and reuse by
// another process is accepted here, like every other ephemeral-port user.
function freePort() {
  const script = `
    const net = require('net');
    const server = net.createServer();
    server.listen(0, '127.0.0.1', () => {
      const { port } = server.address();
      server.close(() => process.stdout.write(String(port)));
    });
  `;
  const result = spawnSync(process.execPath, ['-e', script], { encoding: 'utf8' });
  if (result.status !== 0 || !result.stdout) {
    throw new Error('could not pick a free port: ' + (result.stderr || 'no output'));
  }
  return Number(result.stdout.trim());
}

// Pick this run's port exactly once. Playwright loads this file more than
// once per run — the main process, then a fresh child process for each test,
// none of which shares Node's module cache — so a plain module-level variable
// would give every child its own port while webServer listens on the first
// one. The env var bridges that gap: the first evaluation (the main process,
// before any child is spawned) picks the port and publishes it, and every
// later evaluation in this run's process tree reads the same value back.
function resolvePort() {
  if (process.env[PORT_ENV]) return Number(process.env[PORT_ENV]);
  const port = freePort();
  process.env[PORT_ENV] = String(port);
  return port;
}

const port = resolvePort();
const baseURL = `http://127.0.0.1:${port}`;

module.exports = require('@playwright/test').defineConfig({
  testDir: __dirname,

  // One worker keeps runs deterministic: every test hits this single server
  // from the same machine address, so parallel workers would race the
  // per-address creation rate limit (5 quizzes/second by default) and compete
  // for the same store allowance — on a suite this small there is nothing to
  // gain from parallelism anyway.
  workers: 1,

  reporter: 'list',

  use: {
    baseURL,
  },

  webServer: {
    command: `go run ./cmd/quiz-server -addr 127.0.0.1:${port}`,
    cwd: repoRoot,
    url: baseURL,
    // Always start our own server on the port chosen above: every run gets a
    // fresh store, so nothing from an earlier run can leak into this one.
    reuseExistingServer: false,
    timeout: 60_000,
  },
});
