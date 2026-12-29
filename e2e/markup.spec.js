// Question text that contains HTML must appear as literal text: the page
// builds its DOM with createElement/textContent only, never innerHTML, so a
// prompt carrying tags or a script tag must render inert. These tests start
// their own server on an ephemeral port with a questions file whose prompt and
// one option carry markup; the rest of the suite runs against the default one.

const { test, expect } = require('@playwright/test');
const { execFileSync, spawn } = require('node:child_process');
const net = require('node:net');
const os = require('node:os');
const path = require('node:path');

const repoRoot = path.join(__dirname, '..');
const questionsFile = path.join(__dirname, 'testdata', 'questions.yaml');

let server;
let baseURL;

// freePort asks the OS for an unused port and closes the reservation again;
// the tiny window between close and reuse is acceptable here.
async function freePort() {
  return new Promise((resolve, reject) => {
    const probe = net.createServer();
    probe.listen(0, '127.0.0.1', () => {
      const { port } = probe.address();
      probe.close(() => resolve(port));
    });
    probe.on('error', reject);
  });
}

// waitForServer polls the root page until it answers, up to about 15 s. The
// binary is already built by the time this runs, so in practice this only
// covers server startup and finishes in well under a second.
async function waitForServer(url) {
  const deadline = Date.now() + 15_000;
  while (Date.now() < deadline) {
    try {
      const response = await fetch(url);
      if (response.ok) return;
    } catch {
      // Not listening yet; keep polling.
    }
    await new Promise((resolve) => setTimeout(resolve, 100));
  }
  throw new Error('server never became ready at ' + url);
}

test.beforeAll(async () => {
  const port = await freePort();
  baseURL = `http://127.0.0.1:${port}`;

  // Build the server binary once instead of spawning "go run": killing the
  // compiled program directly takes the whole process down, while a signal
  // sent to "go run" can leave its child behind.
  const bin = path.join(os.tmpdir(), 'quiz-e2e-quiz-server');
  execFileSync('go', ['build', '-o', bin, './cmd/quiz-server'], { cwd: repoRoot, stdio: 'inherit' });

  server = spawn(bin, ['-addr', `127.0.0.1:${port}`, '-questions', questionsFile], {
    stdio: 'ignore',
  });

  await waitForServer(baseURL);
});

test.afterAll(async () => {
  if (server) server.kill('SIGTERM');
});

test('markup in a prompt is shown as text', async ({ page }) => {
  await page.goto(baseURL + '/');
  await page.getByRole('button', { name: 'Start quiz' }).click();

  // Wait for the quiz view to render before checking anything: the wait below
  // is measured from now, not from the Start click. The broken image's onerror
  // handler then runs asynchronously after insertion, so give the error event a
  // moment before reading window.pwned.
  await page.locator('legend').waitFor();
  await page.waitForTimeout(300);

  // A tripwire, not today's detector: browsers never execute <script> tags
  // inserted through innerHTML, and this app's strict CSP (default-src 'none',
  // no script-src-attr) blocks inline handlers however the markup was
  // inserted — so pwned stays undefined even if rendering ever switched to
  // innerHTML. If that policy is ever relaxed, a broken image's onerror would
  // fire and fail this check.
  expect(await page.evaluate(() => window.pwned)).toBeUndefined();

  const legend = page.locator('legend');
  await expect(legend).toContainText('<b>bold</b>');
  await expect(legend).toContainText('<script>window.pwned = 1;</script>');
  await expect(legend).toContainText('onerror="window.pwned = 1;"');

  // The real detector for an innerHTML regression: everything above must have
  // stayed literal text, so no real elements may exist here — an innerHTML
  // switch would turn <b> and <img> into live nodes and fail these counts.
  expect(await legend.locator('b').count()).toBe(0);
  expect(await legend.locator('img').count()).toBe(0);
});

test('markup in an option is shown as text', async ({ page }) => {
  await page.goto(baseURL + '/');
  await page.getByRole('button', { name: 'Start quiz' }).click();

  await expect(page.getByText('<i>italic</i>', { exact: true })).toBeVisible();
  expect(await page.locator('label i').count()).toBe(0);
});
