// The quiz page script. It talks to the JSON API under /api and builds the page
// with createElement and textContent only, never innerHTML, so text from the
// server cannot add markup to the page.
"use strict";

const startPath = "/";
const quizPath = /^\/quizzes\/([^/]+)$/;
// The shape of a quiz ID, as the API spec defines it (a lowercase UUID v4).
const quizId = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;

const view = el("div");
const errorBox = el("p", { role: "alert" });
document.getElementById("app").replaceChildren(view, errorBox);

// el creates an element, sets the given properties on it and appends the children.
function el(tag, props = {}, ...children) {
  const node = document.createElement(tag);
  Object.assign(node, props);
  node.append(...children);

  return node;
}

// callAPI sends a request to the JSON API and returns the status and the
// decoded body. It throws if the server cannot be reached.
async function callAPI(method, path, body) {
  const options = { method, headers: {} };
  if (body !== undefined) {
    options.headers["Content-Type"] = "application/json";
    options.body = JSON.stringify(body);
  }

  const response = await fetch("/api" + path, options);
  const data = await response.json().catch(() => ({}));

  return { ok: response.ok, status: response.status, data };
}

// guard runs an action and shows a message if the server cannot be reached.
async function guard(action) {
  errorBox.textContent = "";
  try {
    await action();
  } catch {
    errorBox.textContent = "Could not reach the server. Try again.";
  }
}

// act disables a control while its action runs, so a click cannot be sent twice.
async function act(control, action) {
  control.disabled = true;
  try {
    await guard(action);
  } finally {
    control.disabled = false;
  }
}

function errorMessage(result) {
  return result.data.message || "The request failed (" + result.status + ").";
}

// show renders a response that carries a quiz state, or says why it does not.
function show(result) {
  if (result.status === 404) {
    return showMissing();
  }

  if (!result.ok) {
    errorBox.textContent = errorMessage(result);

    return;
  }

  showState(result.data);
}

function showMissing() {
  view.replaceChildren(
    el("p", { textContent: "This quiz was not found. It may have expired." }),
    el("a", { href: startPath, textContent: "Start a new quiz" }),
  );
}

function showStart() {
  const button = el("button", { type: "button", textContent: "Start quiz" });
  button.addEventListener("click", () => act(button, startQuiz));
  view.replaceChildren(button);
}

async function startQuiz() {
  const result = await callAPI("POST", "/quizzes");
  if (!result.ok) {
    errorBox.textContent = errorMessage(result);

    return;
  }

  location.assign("/quizzes/" + encodeURIComponent(result.data.id));
}

function showState(state) {
  const parts = [];
  if (state.lastAnswer) {
    parts.push(el("p", { textContent: state.lastAnswer.message }));
  }

  parts.push(state.phase === "Done" ? doneView(state) : questionView(state));
  view.replaceChildren(...parts);
}

// questionView shows the current question with one radio button per option.
function questionView(state) {
  const { prompt, options } = state.question;
  const legend = el("legend", {
    textContent: "Question " + state.questionNumber + " of " + state.totalQuestions + ": " + prompt,
  });
  const choices = options.map((option) =>
    el("div", {}, el("label", {}, el("input", { type: "radio", name: "answer", value: option, required: true }), " " + option)),
  );
  const submit = el("button", { type: "submit", textContent: "Submit" });
  const form = el("form", {}, el("fieldset", {}, legend, ...choices), submit);

  form.addEventListener("submit", (event) => {
    event.preventDefault();
    const answer = new FormData(form).get("answer");
    act(submit, () => submitAnswer(state.id, state.questionNumber, answer));
  });

  return form;
}

function doneView(state) {
  const restart = el("button", { type: "button", textContent: "Restart quiz" });
  restart.addEventListener("click", () => act(restart, () => restartQuiz(state.id)));

  return el("div", {}, el("p", { textContent: "Quiz finished." }), restart);
}

// submitAnswer sends the answer for the question on screen. The server checks
// that number against its own current question: a repeated send whose first
// reply was lost gets 409 instead of skipping a question, and then the page
// fetches the quiz again so the player sees where it really stands.
async function submitAnswer(id, questionNumber, answer) {
  const result = await callAPI("POST", "/quizzes/" + encodeURIComponent(id) + "/answers", { questionNumber, answer });
  if (result.status === 409) {
    show(await callAPI("GET", "/quizzes/" + encodeURIComponent(id)));

    return;
  }

  show(result);
}

async function restartQuiz(id) {
  show(await callAPI("POST", "/quizzes/" + encodeURIComponent(id) + "/restart"));
}

async function loadQuiz(id) {
  show(await callAPI("GET", "/quizzes/" + encodeURIComponent(id)));
}

const match = quizPath.exec(location.pathname);
if (match && quizId.test(match[1])) {
  guard(() => loadQuiz(match[1]));
} else if (match) {
  // Not a quiz ID, so no quiz can exist at this address; skip the request.
  showMissing();
} else {
  showStart();
}
