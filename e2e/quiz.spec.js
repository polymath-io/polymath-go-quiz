// The full quiz flow in a real browser: start, answer through to the end,
// reload mid-quiz, restart, resending an answer whose reply was lost, and the
// two ways an ID can fail to name a quiz. Every test runs against the server
// playwright.config starts with the embedded questions; valid answers always
// advance a question (only invalid ones are rejected without advancing), so
// driving the first radio button on each page gives a deterministic path from
// start to finish.

const { test, expect } = require('@playwright/test');
const { randomUUID } = require('node:crypto');

const MISSING_TEXT = 'This quiz was not found. It may have expired.';

// totalQuestions reads N out of the "Question 1 of N: ..." legend.
async function totalQuestions(page) {
  const text = await page.locator('legend').textContent();
  return Number(text.match(/Question 1 of (\d+):/)[1]);
}

// answerThrough advances a quiz from question one to the done view by always
// submitting the first option, then checks the finished message is there.
async function answerThrough(page) {
  await expect(page.locator('legend')).toContainText('Question 1 of');
  const total = await totalQuestions(page);

  for (let q = 2; q <= total; q++) {
    await page.locator('input[name="answer"]').first().check();
    await page.getByRole('button', { name: 'Submit' }).click();
    await expect(page.locator('legend')).toContainText(`Question ${q} of ${total}`);
  }

  await page.locator('input[name="answer"]').first().check();
  await page.getByRole('button', { name: 'Submit' }).click();
  await expect(page.getByText('Quiz finished.')).toBeVisible();
}

test('start button opens the first question', async ({ page }) => {
  await page.goto('/');
  await expect(page.getByRole('heading', { name: 'Simple Quiz' })).toBeVisible();

  await page.getByRole('button', { name: 'Start quiz' }).click();

  await expect(page).toHaveURL(/\/quizzes\/[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);
  await expect(page.locator('legend')).toContainText('Question 1 of');
});

test('answering every question finishes the quiz', async ({ page }) => {
  await page.goto('/');
  await page.getByRole('button', { name: 'Start quiz' }).click();
  await expect(page.locator('legend')).toBeVisible();

  await answerThrough(page);

  await expect(page.getByRole('button', { name: 'Restart quiz' })).toBeVisible();
});

test('reload restores the quiz at its current question', async ({ page }) => {
  await page.goto('/');
  await page.getByRole('button', { name: 'Start quiz' }).click();
  await expect(page.locator('legend')).toContainText('Question 1 of');

  // Answer one question, then reload: the state lives in the URL's quiz ID,
  // so the server should still know where the quiz stands.
  await page.locator('input[name="answer"]').first().check();
  await page.getByRole('button', { name: 'Submit' }).click();
  await expect(page.locator('legend')).toContainText('Question 2 of');

  await page.reload();

  await expect(page.locator('legend')).toContainText('Question 2 of');
});

test('restart starts the quiz over at question one', async ({ page }) => {
  await page.goto('/');
  await page.getByRole('button', { name: 'Start quiz' }).click();
  await answerThrough(page);

  const url = page.url();
  await page.getByRole('button', { name: 'Restart quiz' }).click();

  await expect(page).toHaveURL(url);
  await expect(page.locator('legend')).toContainText('Question 1 of');
});

test('a submission whose reply was lost does not skip a question', async ({ page }) => {
  await page.goto('/');
  await page.getByRole('button', { name: 'Start quiz' }).click();
  await expect(page.locator('legend')).toContainText('Question 1 of');

  // Forward the first submission to the real server so it is processed, then
  // reply with a gateway error: from the browser's point of view the answer
  // was sent but its response never arrived. The page shows an error and the
  // player presses Submit again, this time sending a question number that is
  // already out of date.
  let lost = false;
  await page.route('**/api/quizzes/*/answers', async (route) => {
    if (!lost) {
      lost = true;
      const request = route.request();
      try {
        await fetch(request.url(), {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: await request.postData(),
        });
      } catch {
        // The server is unreachable; fall through to the lost reply below.
      }
      route.fulfill({ status: 504, contentType: 'text/plain', body: 'gateway timeout' });

      return;
    }

    route.continue();
  });

  await page.locator('input[name="answer"]').first().check();
  await page.getByRole('button', { name: 'Submit' }).click();
  await expect(page.getByRole('alert')).toContainText('The request failed (504)');

  // The second submission is stale and gets refused with 409, so the page
  // fetches the quiz again instead of only showing an error — and it lands on
  // question 2, exactly one step ahead.
  await page.locator('input[name="answer"]').first().check();
  await page.getByRole('button', { name: 'Submit' }).click();

  await expect(page.locator('legend')).toContainText('Question 2 of');
  // The 409 was handled by fetching the quiz, not by reporting an error.
  await expect(page.getByRole('alert')).toBeEmpty();
});

test('an unknown but well-formed quiz ID says so and offers a new one', async ({ page }) => {
  // A random v4 UUID the server has never seen.
  const id = randomUUID();
  await page.goto('/quizzes/' + id);

  await expect(page.getByText(MISSING_TEXT)).toBeVisible();
  await expect(page.getByRole('link', { name: 'Start a new quiz' })).toHaveAttribute('href', '/');
});

test('a malformed quiz ID shows the missing view without calling the API', async ({ page }) => {
  const apiCalls = [];
  page.on('request', (request) => {
    if (request.url().includes('/api/')) apiCalls.push(request.url());
  });

  // Not a UUID at all: the page script should recognise that and skip the
  // request, because no quiz can exist at this address.
  await page.goto('/quizzes/not-a-uuid');

  await expect(page.getByText(MISSING_TEXT)).toBeVisible();
  expect(apiCalls).toHaveLength(0);
});
