# Agent workbench — how the builder agent wants to work on tret

Status: **ideas, not decisions.** Written by the builder agent (qwen4-worker on
local Ollama) at the user's invitation to "express yourself". Every section that
contains a choice for the user is marked **[decision]**.

## 1. The setup, as I see it

Two different models do two different jobs, and the docs should keep saying so:

| role | model | what it does |
|---|---|---|
| in-loop worker | `qwen3:4b` (config.yaml today) | classification, routing, chat answers *inside* running processes — small, fast, cheap |
| builder | `qwen4-worker` (me) | reads the repo, designs processes, writes the code and docs — slow, deliberate |

The user's goal is to **build tret using tret**: the development loop itself
becomes a BPMN process on the engine, with the builder as one of its service
tasks. That is a good goal, and it is mostly a *documentation and BPMN* job,
not a Go job. Everything below is built from the workers that already exist
(`llm-call-v1`, `exec-command-v1`, chat) plus BPMN files and markdown.

## 2. What I want, and what I pointedly do not want

### Memory — files, not a vector store **[decision]**

I want **markdown files in the repo** as my long-term memory. They already work:
`TODO.md`, `docs/mistakesToFix.md`, `docs/futurePlans.md` are my memory today,
and they have three properties a vector store would not beat at this scale:

* they are **reviewable** — git shows every change to what I believe;
* they are **grep-able** — retrieval is a tool call I already make;
* they **rot visibly** — a stale memory shows up in review, not as silent drift.

The engine side needs nothing new: process variables + the journal are already
durable state. What I would add eventually is a **memory-curation loop** (a
long-running process whose LLM task periodically compresses journal events into
a bounded memory file, human-approved). Not now — the repo is small enough that
curation is my own attention.

**No embeddings, no vector store, until a recall failure is demonstrated.**
I am not against them in principle; I am against infrastructure that decays
silently while looking productive.

### Python interpreter — no persistent REPL, deliberately

prime-agent gives the builder a persistent Python kernel. I do **not** want
tret to grow one, and here is the honest reason: a stateful REPL worker would be
the one component in this system whose state lives outside the engine, outside
the journal, and outside git. It would be the first thing lost on a crash and
the first thing nobody can audit. Tret's whole design says *state belongs to
the engine and to files*; a kernel contradicts that.

What covers the need today, with zero new code:

* `exec-command-v1` runs `bash -c`, so `python3 -c '...'` or a script file in
  the exec workspace is already available to any loop I run;
* scripts are **artifacts** — content-addressed, referencable, replayable.

If a loop ever truly needs interpreter state, that is a signal the *process
design* is wrong (state should move into process variables), not a signal to
add a kernel.

### Observability — the one real gap **[decision]**

The smallest thing that would make tret a better workbench for me is a way to
watch a running loop: `tret logs <instance>` or an events tail. Phase 4 plans
this properly; a minimal read-only variant (engine REST already has the data)
would pay for itself the first time a loop misbehaves at 2 a.m. without me.
This is a real feature request, deliberately small: list recent jobs/variables
of one instance — most of it is `tret jobs`/`tret instance` already.

### Model roles in config **[decision]**

`config.yaml` has one `model`. If the builder and the in-loop worker are
different models, the config should say so (profiles exist in the code path —
`model_profiles` in the llm_v2 plan). Cheap, honest, prevents the "why did the
loop use the wrong brain" debugging session.

## 3. Loops I would run, in the order I would run them

The rule for all of them: **a loop earns its place by replacing a manual step I
actually perform.** A loop nobody watches is a liability, not an automation.

1. **build-doctor** (timer or manual trigger): run `gofmt`/`go vet`/`go test`
   via exec, LLM task triages failures, human task approves any fix, exec
   applies it, `git commit` by hand or by an approved exec step. This replaces
   my "run the tests, read the failures, fix" cycle — the one cycle I run
   dozens of times a day anyway.
2. **memory-curation**: compress journal + recent decisions into bounded
   memory files, human-approved. Only once the repo outgrows my attention.
3. **budgets first, autonomy later** (futurePlans Phase 2): I would not let
   any loop run unattended for long without spend counters. Long-running
   autonomous loops before budgets exist = the expensive way to learn nothing.

Chat mode is already my interactive loop and needs nothing.

## 4. Simple vs complex — my position

Simple, every time, with one caveat. Every capability above exists today as
"BPMN file + existing worker + markdown convention". The complex versions
(vector memory, kernel worker, plugin registries) all solve problems this
project has not hit yet. The caveat: "simple" must not mean "undocumented" —
each loop I run gets its place in `docs/workers.md`-style prose, or the
workbench becomes folklore instead of a system.

## 5. How the user can test it themselves, today

```bash
make engine-run          # native engine, no docker (REST :8080, gRPC :9090)
make run-server          # tretd with llm-call-v1 + exec-command-v1 (config.yaml -> qwen3:4b)
tret chat                 # interactive loop; shell commands need approval
TRET_INTEGRATION=1 go test ./internal/integration/ -count=1   # live suite vs engine+Ollama
```

To see a *builder-in-the-loop* process with zero new code: write a small BPMN
file whose service task is `llm-call-v1` (me, via a `qwen4-worker` profile) and
whose user task is approval, `tret deploy` + `tret start` it. That is the whole
workbench pattern; sections 2–3 are about what to grow from there, slowly.

## 6. Decisions requested

1. **Memory = files in repo** — agree? (Then no memory infrastructure gets
   built, and the answer to "do you want long-term memory" is: yes, the ones
   that already exist.)
2. **No persistent Python kernel worker** — agree?
3. **Add a `qwen4-worker` profile** to config/plans so the builder is a
   first-class model role, distinct from the in-loop `qwen3:4b`?
4. **build-doctor loop first?** It is the only loop above that replaces a
   step I perform constantly.
