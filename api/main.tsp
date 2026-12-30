// Based on the TypeSpec REST guide: https://typespec.io/docs/getting-started/getting-started-rest/01-setup-basic-syntax/
// Decorators: https://typespec.io/docs/libraries/http/reference/ (@route, @path, @statusCode, ...) and
// https://typespec.io/docs/libraries/openapi/reference/ (@operationId, @info).
import "@typespec/http";
import "@typespec/openapi";

using TypeSpec.Http;
using TypeSpec.OpenAPI;

/**
 * Quiz API. Each visitor plays their own quiz, identified by a session ID in
 * the path. The ID is an unguessable random value (UUID v4) that works as a
 * bearer key: anyone who holds it can read and change that quiz. It is not
 * authentication. There are no cookies or other credentials the browser
 * attaches automatically, so there is no CSRF token.
 */
@service(#{ title: "Quiz API" })
@info(#{ version: "1.0.0" })
@server("/api", "Relative to the host serving the API")
namespace QuizApi;

/** Whether the quiz is still asking questions. */
enum QuizPhase {
  InProgress,
  Done,
}

/** A question as shown to the player. The correct answer is never exposed. */
model Question {
  prompt: string;

  /** Answers the player may choose from. */
  options: string[];
}

/** The outcome of the most recently submitted answer. */
model LastAnswer {
  correct: boolean;

  /** Human-readable feedback, such as "well done". */
  message: string;
}

/** A session ID: a lowercase UUID v4. */
@pattern("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")
scalar QuizId extends string;

/** Everything a client needs to render the quiz. */
model QuizState {
  /** Session ID of this quiz. */
  id: QuizId;

  phase: QuizPhase;

  /** The question to answer now. Absent once the quiz is done. */
  question?: Question;

  /**
   * 1-based number of the current question. Once the quiz is done it equals
   * totalQuestions. A quiz always has at least one question.
   */
  @minValue(1)
  questionNumber: int32;

  @minValue(1)
  totalQuestions: int32;

  /** Absent until the first answer has been submitted. */
  lastAnswer?: LastAnswer;
}

model SubmitAnswerRequest {
  /** One of the current question's options, compared case-insensitively. */
  answer: string;

  /**
   * The number of the question this answer is for, as shown to the player.
   * A submission whose number does not match the quiz's current question is
   * refused with 409 and changes nothing, so an answer that was sent twice —
   * because its first reply never reached the browser — cannot skip a
   * question.
   */
  @minValue(1)
  questionNumber: int32;
}

model ErrorBody {
  message: string;
}

model BadRequestError {
  @statusCode _: 400;
  @body body: ErrorBody;
}

model NotFoundError {
  @statusCode _: 404;
  @body body: ErrorBody;
}

model ConflictError {
  @statusCode _: 409;
  @body body: ErrorBody;
}

/** The request body is larger than the server accepts. */
model PayloadTooLargeError {
  @statusCode _: 413;
  @body body: ErrorBody;
}

/** The request body is not application/json. */
model UnsupportedMediaTypeError {
  @statusCode _: 415;
  @body body: ErrorBody;
}

/** An unexpected server error. The message does not reveal internal details. */
model InternalServerError {
  @statusCode _: 500;
  @body body: ErrorBody;
}

/** The server cannot start another quiz right now, for example because it holds too many. */
model ServiceUnavailableError {
  @statusCode _: 503;
  @body body: ErrorBody;
}

/** One client made too many requests in a short time; the request was rejected before any work started. */
model TooManyRequestsError {
  @statusCode _: 429;
  @body body: ErrorBody;
}

model CreatedQuiz {
  @statusCode _: 201;

  /** Path of the new quiz, /api/quizzes/{quizId}. */
  @header location: string;

  @body body: QuizState;
}

model QuizPath {
  /** Session ID returned when the quiz was created. */
  @path quizId: QuizId;
}

@route("/quizzes")
interface Quizzes {
  /** Start a new quiz with its own state. */
  @post
  @operationId("createQuiz")
  create(): CreatedQuiz | InternalServerError | ServiceUnavailableError | TooManyRequestsError;

  /** Get the current state of a quiz. */
  @get
  @route("{quizId}")
  @operationId("getQuiz")
  get(...QuizPath): QuizState | BadRequestError | NotFoundError | InternalServerError;

  /**
   * Submit an answer to the current question, named by `questionNumber`. The
   * response is the quiz state after the answer, including `lastAnswer`. A
   * submission whose `questionNumber` is not the quiz's current question gets
   * 409 and leaves the quiz unchanged.
   */
  @post
  @route("{quizId}/answers")
  @operationId("submitAnswer")
  submitAnswer(...QuizPath, @body request: SubmitAnswerRequest):
    | QuizState
    | BadRequestError
    | NotFoundError
    | ConflictError
    | PayloadTooLargeError
    | UnsupportedMediaTypeError
    | InternalServerError;

  /**
   * Reset the quiz to its first question and clear the previous result. Works
   * in any phase, including after the quiz is done.
   */
  @post
  @route("{quizId}/restart")
  @operationId("restartQuiz")
  restart(...QuizPath):
    | QuizState
    | BadRequestError
    | NotFoundError
    | InternalServerError;
}
