# AGENTS.md — how an AI agent runs a ReasonR model on the engine

The language, the work loop with `reasonr check` and the JSON format of diagnostics are in the compiler's [AGENTS.md](https://github.com/reasonr-lang/reasonr-compiler/blob/main/AGENTS.md). This file is about running a model: acceptance tests, the HTTP API, MCP and tests through the UI.

## Acceptance tests

`reasonrd test --format json <module>` (in a project with `reasonr.yaml` — `reasonr test --format json`: on the project's engine) runs the acceptance tests (`*.test.rr`): the base model and every extension, `--extension <name>` — one model. A failure is either a mistake in the model logic or a wrong expectation of the test: read `message`, and if needed rerun that test with `-v` (`reasonrd test -v <file>:<line>` — `file` and `line` from the report) to see the steps, errors, notifications and external requests of each step. While you edit the model, run only the affected tests: `reasonrd test --affected --base origin/main <module>`; before a commit — a full run.

## The JSON format of tests (version 1)

`reasonrd test --format json` prints one object:

```json
{
  "version": 1,
  "models": [
    {
      "module": "examples/taxi/src",
      "extension": "acme",
      "passed": 5,
      "failed": 1,
      "tests": [
        {
          "name": "The car plate is unique",
          "file": "examples/taxi/src/contexts/Ordering/order.test.rr",
          "line": 58,
          "passed": false,
          "status": "failed",
          "failures": [
            {
              "kind": "missingError",
              "section": "then",
              "file": "examples/taxi/src/contexts/Ordering/order.test.rr",
              "line": 66,
              "step": "error plateTaken",
              "expected": "plateTaken",
              "message": "expected error plateTaken, got: none"
            }
          ]
        }
      ],
      "excluded": [
        {
          "name": "A customer orders a taxi",
          "file": "examples/taxi/src/contexts/Ordering/order.test.rr",
          "line": 12,
          "status": "excluded",
          "reason": "acme has a 5000 limit",
          "extension": "acme",
          "at": "examples/taxi/src/extensions/acme/contexts/Ordering/order.test.rr:3"
        }
      ],
      "notRun": [
        { "name": "The car plate is unique", "status": "notRun", "driver": "web", "reason": "chromium: … (reasonrd web install)" }
      ],
      "pending": [
        { "name": "A blocked customer orders nothing", "file": "examples/taxi/src/contexts/Ordering/order.test.rr", "line": 80, "status": "pending", "reason": "blocking is not made yet" }
      ],
      "declared": 8,
      "pendingAll": 1
    }
  ]
}
```

| Field | Description |
|---|---|
| `models` | Runs by model: the module and the extension (the base model has no `extension`), the number of passed and failed tests |
| `tests` | Tests in declaration order: the name, the file and the line of the `test` declaration, `passed` and `status` (`passed` or `failed`), `durationMs` — the time of all runs of the test on all drivers; with `-v` — also `steps` |
| `excluded` | The base tests the extension excludes (`exclude(test:, reason:)`): the test's place, `reason`, `extension` and `at` — where the extension excludes it. They do not run; with `--compare` they run and `result` holds the run as an item of `tests`, whose failure does not fail the run: it shows what the extension changed. A base test marked `@required` cannot be excluded (E1013) |
| `scenario` | A failed test's steps in words, when the run has no sources: `reasonrd test model.rrm` runs the tests of a test model file (`reasonr build --test -o model.rrm`), which holds the tests compiled and their scenarios, not their code |
| `contracts` | `reasonrd test --contracts dir module` runs the consumers' contracts in `dir` (`*.contract`, made by `reasonr build --contract`) against the base instead of the module's tests: each consumer's `*.contract.rr` tests as the model `contract-<consumer>`, on the memory driver; a surface item a contract uses that the base no longer has is a line of its own and fails the run |
| `pending`, `declared`, `pendingAll` | `pending` are the tests marked `@pending("reason")` the filters chose: checked, not run (`--pending` runs them as items of `tests`, with their `pending` reason). `declared` are the model's tests and `pendingAll` those of them marked `@pending`, whatever `--run`, `file:line` or `--affected` chose: done is `passed` of `declared` at most, never more. `--no-pending` fails a model with `pendingAll` above 0 |
| `notRun` | The tests a driver had no stand for (no browser for `web`, no device or app build for `mobile`): the test, the `driver` and the `reason`. The run goes on on the other drivers |
| `failures` | The test's failures. `file` and `line` are the line of the step or check (`then`), and for an unexpected error — the line of the `when` step; `section` is `given`, `when` or `then`; `step` is the step or check as written in the language, with identifiers as test variable names; `says` is the step as people read it, the caller and the command's `@title` with the arguments (absent without a title); `message` is the message |
| `kind` | `step` — a `given` step or a query in `then` returned errors (`actual`); `fault` — an execution fault (overflow, division by zero, a limit); `ui` — `--driver web`: the action is not available in the UI (no place, the place is hidden by `if`, no row), the reason is in `message`; `missingError` — the expected error is not among the errors of `when`; `unexpectedError` — an error of `when` is not listed in `then`; `missingNotification`, `missingRequest` — the expected notification or external request is not among those sent (`actual`); `mismatch` — the field `field` of the result equals `actual[0]`, not `expected`; `events` — `event(…)`: the `when` step raised the event `expected` a number of times other than `field` ("at least 1" without `count`), `actual` are the events of its type raised, sensitive fields hidden; `noResult` — the query returned no value for `matches`; `fake` — a command a fake called returned errors |
| `steps` | With `-v`: the `section`, the `text` of the step, `says` — the step by its command's `@title`, and its outcome — `errors` with `errorSays`, their texts by `@title` ("" for an error without one), `notifications` (with the recipient `to`), `requests` |
| `run` | The test run number (from 1) on a failure, if the test ran several times: on several drivers (`--driver api,web`) or through several web places; absent in the first run |
| `driver` | The run's driver on a failure: `api`, `web`; absent for `memory` |
| `uncovered` | `--coverage ui` (`--driver web`): places of the model's apps no step went through |
| `uncoveredTransitions` | `--coverage transitions` (`--driver memory`): transitions of state machines no test went through |
| `uncoveredMembers` | `--coverage model` (`--driver memory`): public commands and queries no test step calls, events no test raises, errors no test expects |

The rules of `then` checks (RFC §27.1): the errors of the `when` step are compared with the listed ones exactly, as a set; notifications and external requests — "contains"; arguments and `matches` fields — only the written ones. A notification without `to` in `then` matches any recipient. Step arguments are as for an API client: an omitted parameter gets its default, `PageRequest` — `size 20`. `matches` compares only value objects: the result of a page query cannot be checked that way. Each test runs on an empty engine at the current time: `clock(+20s)` moves the clock forward (the timers that come due fire), `clock(-30d)` moves it back; tests do not compare dates, time is relative to `now`. `given` allows `let`, `for`, `while`, `if` and `range(n)`; `faker.name()`, `faker.phone()`… give plausible values, deterministic by the test name and `--seed` (an error in the model, E0222).

Coverage: `--coverage ui,transitions,model` — any of the reports, comma-separated. `ui` — the places of the apps no step went through (counted on `--driver web`); `transitions` — the transitions of state machines no test went through; `model` — the public commands and queries no step calls (in `given`, `when` or `then`) and no fake calls, the events no unit of work raised, the errors no `then` expects (both on `--driver memory`, the reference). A trait's member counts once, wherever a test touches one of its copies; what the framework writes (machine checks such as `wrongState`, fan-outs, standard library traits) is not counted. A query reached only through another query, an event raised only by a command no test runs, an error no test provokes — each is listed; make the lists empty. An error that guards an invariant no sequence of public calls breaks is marked `@invariant` in the model: no test can expect it, so it is not listed — and a test that does expect one is (the mark is wrong). The coverage of code (every branch of an `if`) is on the roadmap.

Exit codes of `reasonrd test`: 0 — every test passed, 1 — failures or model errors (the diagnostics go to stderr; fix them with `reasonr check`), 2 — a fault.

## Checking through the HTTP API

`reasonrd dev <module>` serves the model's API and UI in memory on `:8080` in test mode (development only): the data tenants are `default` with the base model and one per extension, external systems run on fakes, `*.rr` changes are picked up (model errors go to the log, the previous program keeps working). The same without watching — `reasonrd --model <module> --test`. The caller is set with the header `Authorization: Test actor=<Actor>:<id>` or `Test role=<role>` (`tenant=<tenant>` — the data tenant). A command is `POST /api/{Aggregate}/{id}/{Command}` with the arguments in a JSON body, a create command is `POST /api/{Aggregate}/{Command}` without an id (the issued `id` is in the response), a query is `GET /api/{Type}/{Query}?argument=…` (`PageRequest` — the parameters `size` and `cursor`). Names in paths and headers are full (`Ordering.Order`, as in `/openapi.json`) or short if the model has only one such name (`Order`); roles are shared by the project (`admin`). Responses: 200 `{"status":"accepted","position":…,"notifications":[…]}`; 422, 403, 400 — `{"status":"rejected","errors":[{"name":…,"args":{…}}]}` (`invalidArgument` has `path` and `rule`); 500 — `incident`, the details are in the server log. Values are canonical JSON (RFC §31.3), the API description is `GET /openapi.json`.

The tools of a model's authors are an MCP server too: `reasonrd mcp --dev [--config engine.yaml] [--ui dir] <module>` on stdio serves `check`, `format`, `explain_code`, `explain`, `docs`, `test`, `impact`, `states`, `graph`, `sensitive`, `dev_start`/`dev_status`/`dev_stop`, `demo_list`/`demo_load` and `manual_test`, on that one module, writing only its files (format), the dev server on localhost; a platform's engine serves the same. The model is available to agents over MCP (RFC §31.3.2): `POST /mcp` in test mode, locally — `reasonrd mcp --stdio --as actor=Customer:<id> <module>`; the tools are the public commands and queries available to the caller, and tests go through them with `--driver mcp`. Acceptance tests through the API — `reasonrd test --driver api <module>`: the engine starts a test mode server itself (`--url http://localhost:8080` — one already running), each test runs in its own ephemeral tenant, and the report is the same as for `--driver memory`. To make the queries of an ordinary tenant run on fakes, set `integrations: { default: { type: fake } }` in `engine.yaml` and create a fake with the command `POST /_test/default/fakes/{System}/{Command}` with the arguments in the body, for example `Matching/Setup`.

## Tests through the UI

`reasonrd test --driver web <module>` runs the acceptance tests in a browser against a test mode server (without `--url` the engine starts it itself). `--driver api,web` runs each test through the API and through the UI places. The driver is in `reasonrd` (the web repository's `driver` package, linked by the distribution); the browser — `reasonrd web install`.

- `given`, `clock(…)` and the answers of external systems go through the test API. `when` steps and `then` queries go through the places of the caller's apps (RFC §22.10): a screen with parameters from the step arguments, a list row, a form, inputs, submit.
- If a step has several places, the test runs k times; failures from the second run on carry `run`.
- A `ui` failure means the place is hidden by `visible:`, the caller does not have it, or the row was not found. A `when` step from which the test expects errors passes when the place is hidden: the UI rightly did not allow the action.
- A step error the server returned but the UI did not show with the label `error:<name>` is a driver fault (code 2).
- A query a picker runs (an `EntityPicker`'s search) goes through a form or a filter that has the picker: the driver opens its sheet, fills the inputs the search reads, types the text into the picker and reads the answer. When no place of the caller reaches it (the input is on a record's screen the step does not name, or on a desk the caller does not see), and for a query no app shows to anyone, the step runs through the API, as a `given` step does.
- `--coverage ui` prints the places without steps: add a test that goes through the place.
- `--place <place>` runs the steps of that method only through that place.
- `--artifacts <dir>` saves screenshots of failures, `-v` prints the steps.
