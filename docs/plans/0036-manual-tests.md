# Plan: manual test runs — a person clicks a test through the real UI

| | |
|---|---|
| **Basis** | [Roadmap](https://github.com/reasonr-lang/reasonr-compiler/blob/main/docs/roadmap.md), §1 (tests: affected, demos, workers, manual runs). The author's requirements of 2026-12-08:<ul><li>a list of tests to check by hand, made by hand or from a commit or a diff;</li><li>the list opens in its own tab; a test is chosen; its steps are shown with check marks;</li><li>the app opens in another tab, and the tester (a product engineer) clicks the test through by hand;</li><li>each step gets its check mark as the tester reaches it;</li><li>the goal is that a person checks the real UX.</li></ul> |
| **Status** | Done 2026-12-08 (§7); the coordinator of several testers is dropped |
| **Branch** | `plan-0036` in reasonr-engine and reasonr-web |

---

## 1. The idea: a manual driver

A test already runs on the `memory`, `api` and `web` drivers (RFC §27.3). The `web` driver executes every `when` command through a place on a screen (§22.10): it opens the screen, fills the inputs and submits.

**The `manual` driver** works in the same way, except that a person does the steps. It shows the person what to do and waits for the engine to see it done:

```sh
reasonrd test --driver manual src                       # every test, chosen in the checklist
reasonrd test --driver manual --ui ../app-ui/dist src   # the apps with their own primitives
reasonrd test --driver manual --affected main src       # the tests the changes since main affect (§27.4)
reasonrd test --driver manual Booking/tests/request.test.rr:58
```

Like any driver, the run uses a server in test mode (its own, or `--url`) and gives each test an ephemeral tenant. The report has the usual format (`--format json`), with driver `manual`.

## 2. What the tester sees

**The checklist tab** (`/_manual/` on the test server):

1. **The list of the run's tests** with their status: not started, running, passed, failed, skipped. The run gets its tests in one of these ways:
   - by name or file in the command line;
   - by `--affected <rev>`, from a commit or a diff;
   - by ticking tests in the list.
2. **The chosen test's steps**, each with a check mark. Every step, `given` and `when`, has a **"Run" button**: the system does that step itself through the test API, as the `api` driver would, and ticks it with the mark "done by the system". Without the button, the person does the step in the app by hand. The steps go in order: a step's button is available once the steps before it are done, by hand or by the system.
   - **The run mode** is chosen in the page before a test starts, and can be changed during it:
     - **"Everything up to `when`"** (the default): the system runs the `given` steps at once, as the `web` driver does, and the person starts from the first `when`;
     - **"Step by step"**: nothing runs by itself; for each step the person either clicks it in the app or presses its "Run".
   - A `given` step done by hand is ticked as a `when` step is (§3): its command, by its actor, in the test's tenant. A step that no place on any screen calls, such as an administrator's setup through the API only, says so and offers only "Run".
   - each `when` command says who acts and where: "**Rider** (Emma) in **Rider → Home**: `Book` — pickup *110 Congress Ave*, class *Comfort*". It names the actor, the app, the screen, the place and the test's values as hints;
   - `then` checks are listed under their step.
3. **"Open the app as Rider"** opens the app in a new tab, signed in as that step's actor in the test's tenant, through the portal (plan 0035, P1). A test with several actors (a rider and a driver) gets a tab per actor. Each tab already keeps its own session.
4. **Buttons for each test:** pass, fail, skip, restart, and a note on the UX, such as "the button is hidden under the keyboard".

## 3. How a check mark appears

The engine knows each command that comes from an app: `POST /app/{app}/{screen}/{node}` names the place, and the caller and the tenant are known.

1. **A step done by hand is reached**, a `given` or a `when` one, when a command with the step's method, by the step's actor, succeeds in the test's tenant.
   - The place it came from is shown. A different place from the one suggested is not an error.
   - **The values:** the step compares the arguments with the test's. If they differ, the step is ticked with a warning "done with other values", and its `then` checks run anyway.
2. **`then` checks run by themselves** right after the step, through the test API:
   - queries, errors and notifications to the initiator, as the user got them (the runtime's receipts, pilot plan F16);
   - notifications to other actors and external requests.

   Each check gets its own mark. A failed one shows the expected and the actual value.
3. **New entities keep the test's ids.** The runtime takes a created entity's id from the test, as the `web` driver already does (`window.__reasonr.target`). So `[r].Book(…)` creates the ride `r`, and the later steps about `r` find it.
4. **Steps a person cannot do** are run by the system when the tester reaches them, in either mode, and get the mark "done by the system":
   - `clock(…)`, which moves the test's virtual clock;
   - the answers of external systems (`.as(matching)`);
   - `meanwhile`.
5. **An error the test expects** (`then … fails with`) is reached when the command fails with that error, and the UI showed it. The runtime's receipts say so.

The checklist follows the engine live, over the same WebSocket notifications the apps use.

## 4. Results

- **The run's report:**
  - a test passes when all its steps and checks are ticked and the tester presses "pass";
  - a test fails if a check failed or the tester pressed "fail";
  - the tester's notes go into the report.
- **One tester.** A run is one person's; several testers each run their own (the author's decision of 2026-12-08: no coordinator). `--notes` keeps the run's report as it goes, so a run left unfinished keeps its results.
- **No coverage.** Manual runs do not count towards `--coverage`. They check the experience, not the logic.

## 5. Decisions to make

| | Question | Proposal |
|---|---|---|
| M1 | Where the checklist lives | A page of the engine's test mode, built in `reasonr-web` like the portal |
| M2 | Different values entered | Tick with a warning; the `then` checks decide |
| M3 | A saved list of tests | A run is made from names, files, `--affected` or ticks in the page. A list file in the project only if needed |
| M4 | Steps through a place the test does not suggest | Allowed: the person may find another way, and the report names the place |
| M5 | The run mode | "Everything up to `when`" by default, "step by step" by choice; a "Run" button on every step in both modes (the author's requirement of 2026-12-08). The report says which steps the system did and which the person did |

## 6. Stages

| Stage | Result | Done when |
|---|---|---|
| T1. The driver | `--driver manual`: both run modes; "Run" on any step through the test API; waiting for a step done by hand in the tenant; the `then` checks; the test's ids for new entities | A pilot booking test is clicked through in the Rider app and every step is ticked |
| T2. The checklist | The page: the list, the steps with hints and live marks, "open the app as", the buttons and notes | A product engineer runs `--affected main` and checks the changed screens |
| T3. Several actors and the system's steps | A tab per actor, `clock`, the answers of external systems | A ride from booking to the end with a rider and a driver in two tabs |
| T4. The report | The tester's comment on any step and note on the test go to the report; a Markdown report of the run after each test (the author's decision of 2026-12-08: no coordinator of several testers) | A run's notes have every verdict, comment and step |

## 7. Progress

| Stage | State |
|---|---|
| T1. The driver | Done 2026-12-08. `reasonrd test --driver manual [--mode given\|steps] [--checklist addr]`. The test mode server keeps the commands places send in a tenant (`internal/testwatch`; `GET /_test/{tenant}/commands?from=&wait=`, a long poll) and the identifiers a test chose for its create commands (`POST /_test/{tenant}/targets`): a person's create in the app takes the test's id. A step done by hand is ticked when its method comes from its actor (and on its target); its answer — errors, the notifications to the initiator, then those to others and the external requests — is the step's result, and different values give the warning. "Run" does a step through the test API. The then checks, `clock`, external systems' answers, fakes' setup and `meanwhile` are the system's. The runner tells the run its test before the run (`testrun.ManualRun.Begin`) and takes the tester's verdict and note after (`End`); the report says who did each step and where. A run is one test at a time, and Ctrl-C ends it. `TestManual` (internal/server) does a given step through an app's place and has the system Run the when step; the pilot's "A rider changes the profile" was clicked through the rider app in a browser |
| T2. The checklist | Done 2026-12-08: the run's tests as it reaches them, the steps with their actor, app, screen, values and title, live marks, the mode, Run, "Open <app> as <actor>" — the app's screen opens signed in through `#test=…` in the address (reasonr-web runtime), the verdict with a note |
| T3. Several actors and the system's steps | Done 2026-12-08: each step has its own "Open … as" link, so each actor gets a tab; the system's steps as in T1 |
| T4. The report | Done 2026-12-08: a comment on any step in the checklist (Comment) and the note at the verdict; both in the text and JSON reports; `--notes run.md` writes the run's Markdown report after each test — the verdicts, the failed checks, the notes, who did each step and where, the warnings and the comments — so a run left unfinished keeps what was done. `TestManual` comments on a step and checks the notes; `TestNotes` the format. The coordinator of several testers is not needed (the author, 2026-12-08) |

### Deviations

1. **The checklist is the driver's page**, not the engine's (M1): `reasonrd test` serves it at `--checklist` (127.0.0.1:7357), plain HTML with no build. The test server may be another machine (`--url`); the page and the run are the tester's.
2. **The steps come from a preview.** A driver learns a test's steps one by one, so before the tester starts, the test runs once through the test API in a tenant of its own, which lists its steps and says whether it fails anyway.
3. **An expected error** (§3.5) is reached when the command's answer has it; the runtime's receipts are not asked whether the UI showed it.
4. ~~The list holds the tests the run reaches.~~ Since 2026-12-08 (the author: "any test can be chosen") the list has every test of the run's selection, grouped by file, with a filter. The tester picks any test, in any order, again if needed (its last run counts), goes back to the list from a test not started, and ends the run with "Finish the run"; the tests not picked stay out of the report (`kind.TestRuns.Pick`, `testrun.ErrLeft`).
5. **The app's own UI build**: `reasonrd test --ui <dir|url>` (and `reasonrd serve --ui`) has the test server in process serve a web runtime build with the app's own primitives, as `reasonrd dev --ui` does; without it the apps show the bundled standard catalog. The pilot runs with `--ui ../pilot-ui/web/dist`.
6. **A rejected attempt is not the step.** When a person's command is rejected and the test has the step succeed (its preview answered without errors), the step keeps waiting: the checklist shows the rejection, a create takes the test's identifier again, and the report notes the rejected attempts. A step the test expects to fail is done by the rejection, as before. Found on the pilot: the booking tests set rates without a vehicle class, so the rider app had no class to pick and every request was rejected with noRates.
