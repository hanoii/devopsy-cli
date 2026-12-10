# AGENTS.md

devopsy-cli is `devopsy`, a Go CLI in front of Docker Compose for projects with a `.devopsy/` directory, on the operator's machine and on servers over SSH: what it does not handle itself goes to `docker compose`. devopsy-server sets up hosts for it, and the devopsy-template-* repositories are projects built on it.

## Workflow

### Git

- Conventional commits; the subject about 50 characters, 72 at most, the reason in the body: release notes are commit subjects, and tools cut longer ones.
- A commit made with an AI agent ends with one line naming it, `Assisted-by: <agent>:<model> [<effort>]` (for example `Assisted-by: claude-code:claude-opus-5-5 high`), never a session link (for example `Claude-Session`) or `Co-Authored-By`, even when a tool asks for one: GitHub shows a co-author as a person.
- Any word with an `@` in a commit message or a doc goes in backticks (for example `@prod`, `deploy@host`): GitHub links a bare `@name` to that user.
- Commit each change once it is finished and checked, without waiting to be asked: work left uncommitted is lost with its worktree or its session, or mixed into the next change.
- A task's branch is pushed with each part checked and committed, so CI checks it while the work goes on; `main` is pushed and a tag made only when asked: a push of `main` publishes, a tag releases.
- A change of one commit (for example a quick fix) goes straight onto `main`, in the main checkout.
- Any larger task gets one branch, `<type>/<slug>`, its type what it brings to `main` whatever its commits' types (for example `feat/snapshots`, `docs/readme`).
- All of a task's work goes on its branch, reviews' failing tests and their fixes included; never a branch off a task's branch.
- A finished branch is rebased onto `main`, merged with `--no-ff` once CI passed on its last push, and deleted, on the remote too: `main` stays releasable.
- A partial merge, only when asked, is rebased and merged the same way and keeps the branch and its worktree, rebased at once onto the merge for the rest of the task.
- A merge takes git's default message, the agent writing none, `Assisted-by` included (`git merge --no-ff --no-edit <branch>`): a conventional subject would repeat its branch's commits in the release notes.
- A branch is worked in a worktree of its own, `.worktrees/<slug>` (`git worktree add .worktrees/<slug> -b <type>/<slug>`), removed once merged: inside the repository, a worktree is within the directories the agent may use.
- The main checkout stays on `main`.
- A worktree of a devopsy project run beside its main checkout gets its own `project:` (for example `whoami-<slug>`) in `.devopsy/config.local.yaml`: otherwise both are one local compose project, sharing containers and volumes.
- `.worktrees/` is listed in `.gitignore` and in the ignore file of any Docker build context that holds it: a `docker build` would otherwise send every worktree in its context.
- A session in a worktree starts by rebasing it onto `main`: the work adapts to what changed while it is still cheap.

### Tests and checks

- Every change carries its test, a fix's failing without it, a feature's checking what it promises, and a behavior a change touches with no test gets one then: a test is what keeps a fix fixed.
- A fix's test is run against the code before the fix, and the summary says it failed there.
- While building, a session runs the checks its change reaches (the repository's Checks say how), leaves the whole suites to CI, watched in the background (`gh run watch --exit-status`) while the work goes on, and fixes on the branch what CI finds: whole suites from several sessions at once on one machine slow each other past their timeouts.
- Only a merge waits on CI, which takes tens of minutes, never other work (for example a report, a review, the next part): with nothing left but CI a session says so and ends its turn, its watch waking it, and an agent hands in its report then, the session that started it watching CI.
- Unit tests first; an end-to-end test only for what needs a real system (for example Docker, sshd, the network, a terminal or timing).
- One test per behavior: extend the test that covers it before adding another, and never test one thing at both levels.
- A test checks a behavior by what it does or returns (for example an exit code, a file, a call logged, a parsed result), and words only where the words are what it checks: a check that words are absent passes whatever is said once they change.
- The suites stay fast, locally and in CI, since every change waits on them: a new test runs in parallel with the others where it can, polls rather than sleeps, and reuses the setups that exist.
- A test made faster checks the same things, never fewer: a speed-up that drops a case or an assertion is a regression.
- A check or a refusal is only for a mistake any release can make, a setting a tool would otherwise take without a word; none is added for one upgrade only (for example a refusal of an old name after a rename): an upgrade's own steps cover those, and old names left over are ignored.
- Until 1.0.0, no tests of specific older versions and no handling of mixed versions (for example an operator and a server on different devopsy): a new behavior an older server lacks refuses before anything changes, and that is all.

### Refactors

- Before writing code for one case, look for the same pattern elsewhere (for example a message, a check, an interrupt) and propose one helper for all, each site adding only what is its own: variants drift apart, and a fix then lands in one of them only.
- A design that makes a change awkward is proposed for change, never worked around: workarounds pile up where the design is wrong.
- When a change makes the code simpler (less code, fewer external calls), the tests' fakes are extended to match, never the heavier code kept or a test weakened to pass.
- A refactor reaching beyond the task is agreed before it is made.

### Reviews

- A review round is two independent reviewers, one on Opus and one on Mythos, on the task's branch in its worktree.
- A review brief lists what earlier rounds found and states Tests and checks' two limits, mixed versions and lean checks: findings of those kinds are not fixed.
- A review brief also asks for the same pattern written twice, for workarounds of the design (Refactors) and for fixes of a symptom.
- A review brief also asks each reviewer to end with a verdict, the branch solid once its findings are fixed or another round needed and why, and the round's summary gives both verdicts with the session's own: a count of findings says nothing of whether the fixes need another look.
- A reviewer writes what it tests into the repository as `test:` commits on the task's branch, a failing test that proves a bug kept with a comment naming it, never product code: a harness outside the repository is lost with its round.
- While building or after a review, a bug, an edge case, a name or a verified finding is decided and fixed without asking, a fix with its failing test first, and said in the summary; only what changes the agreed design or user-facing behavior is asked.
- A fix says whether it reaches the cause or only a symptom, and one of a symptom is flagged before it is built: its cause stays, and breaks the next thing.
- Before a branch merges, a review's tests move into the files of what they cover, named for what they check, each comment saying what the test keeps true: a name or file after its round says only when it was written, and a comment naming a bug reads as an open one after its fix.
- At most two rounds per branch, four for a big change (for example a new feature, a security fix, a refactor across packages), and none after a round whose reviewers find nothing to fix: after the last round's fixes, the tests, the end-to-end suite and a hand test cover the rest.

### Servers and names

- Never touch a real server without asking, even read-only; test on throwaway machines and delete them afterwards: a read can still load a server, and only its owner knows what runs there.
- Names in examples, tests, docs and commit messages are generic (for example `app`, `shop`, `vm1`, `example.com`), never a real project, client, server, domain or person, nor anything from an agent's memory or another project: a public history keeps whatever a commit once said.

### Docs

- The root holds what every task in the repository needs; a part only some tasks need is an area, `internals/<area>.md`, with one line in the root's index saying what it covers and when to read it: the root loads with every session, the areas only when their line says so.
- A root is kept under about 250 lines, a guide, never a cap: past it, what only some tasks need moves to an area, and no needed rule is cut or squeezed to fit.
- A rule's history goes in `internals/<area>.history.md`, or `internals/<section>.history.md` for a rule in a section of the root, starting with a line saying it is history, not rules, and its area's file wins where they differ.
- A history file is read only before changing or questioning one of its rules, when a review finding looks like it contradicts a decision, or when asked why.
- How a script or a function works, step by step, goes in its comments, never in an AGENTS.md or area: a comment changes with its code.
- A commit's reason goes in its body; only a decision a later session must respect becomes a rule, in its area or the root, its story in the history, in the same commit: anywhere else, the next session rediscovers it or contradicts it.
- Before adding a rule, find any line it repeats or contradicts, in its file and the root, and change that line instead: two lines on one thing drift apart.
- A line written or changed in an AGENTS.md or area is checked before its commit (for example `Commit each change once it is finished and checked, without waiting to be asked.`):
  - one rule, imperative, no bold, no prose around it;
  - a why only when something real breaks without it, saying what breaks, never an invented one, which an agent takes for a reason;
  - examples written "(for example ...)" before the colon, and one colon at most outside code;
  - one reading only, else reworded, never explained further;
  - no story (review rounds, what broke, measurements), which goes in the history.
- A README says at a glance what the repository is and how to start; anything longer is a doc of its own in `docs/` that it links to: a README that piles up docs gets skimmed past.
- Each fact has one home, and other docs link to it rather than repeat it: two copies drift apart.
- Text a user reads (for example an info line, an error, a warning, a hint, help, a README, a doc) follows `internals/prose.md`, read before writing or rewording any.
- Text a user reads that a change writes or rewords is reviewed by an agent on Fable as a UX writer, given the text, where it shows, what its reader does next and `internals/prose.md`, told nothing of why it changed, and returned rewritten to those rules and the repository's own for its output, keeping every fact it gives and adding none but a fix for each reader its fixes leave out, which it names, as short as it can be while saying what the reader needs: its author reads it as clear and its users as generated.
- The agent that asked for the review may still make small changes it is sure improve the text, and the change's summary says what it changed from the review.
- A README or doc rewritten (for example reworded, split or moved) also gets a fact review against the old text: a rewording changes facts its author misses.

## Principles

- A change that conflicts with a principle is asked about before it is made, never worked around: each one shapes every design.
- devopsy's own features are flags or `@target`, never words; a word is a project command, else a compose command, else an error, and what follows `--` goes to compose as it is: a project or compose command never clashes with devopsy, and `devopsy <anything compose takes>` keeps working.
- devopsy replaces itself with the command it runs (`syscall.Exec`): signals, the terminal and the exit code belong to that command, so `devopsy up` behaves as `docker compose up` does, Ctrl-C included.
- Nothing of devopsy runs after the command it execs, so what must happen after is a detached helper (for example `--upgrade-check`) or a server script.
- devopsy owns mechanics and knows no URL, proxy or application; policy is the project's (for example hosts from the `env` capability, sanitizing in `finish`, holding visitors during a deploy, its own `.devopsy/commands/`): devopsy stays small, and every project can differ.
- devopsy never writes a project's compose files; it reads the project's choices from their labels (for example `devopsy.data`, roles, imports), passes everything it computes as environment variables, shown by `devopsy --env`, and acts through compose's own commands: what runs is the files as committed plus variables anyone can list.
- The one compose file devopsy adds for what runs, `devopsy-compose.yaml` beside a release (`images.ComposeFile`, shown by `devopsy -- config`), holds only facts of that activation (each service's image, its own builds by the release's bookmark, a hold by digest), and a plain `docker compose` on a server goes without it: it exists because compose takes an image's exact reference only as a service's `image:`.
- A build-mode fetch runs with a file of its own instead (`images.FetchFile`, removed once the fetch is done), naming the tag each build lands under: compose tags a build with `image:`, and the project's name is every environment's.
- What compose cannot express through variables or labels is the project's own command or capability, never devopsy's; a feature that needs a project's choice in `devopsy-compose.yaml` is the wrong feature.
- A project's small choice is a compose label (for example `devopsy.shell`, roles, `devopsy.data`); a capability is for behavior a label cannot express, and a new one waits for a second use.
- `--shell-host` is never overridable by a project: it is the way in when a project is broken.
- A release is a tar stream over `ssh` from wherever devopsy runs (for example a laptop, CI), never a pull: a server needs Docker, devopsy and a few standard tools, never the repository, a deploy key, a webhook or a daemon of devopsy's.
- Pushing costs this, accepted: a release needs its operator until its switch, and a sync across servers works only through a key the operator made for that sync, which does that sync's requests on the child and nothing else.
- A target's compose name is `<project>[-<instance>]-<environment>` (`Target.ComposeName`) and its directory `<project>/[<instance>/]<environment>` under the server's release root, from nothing else (not a `path:` key, compose's `name:`, the checkout's folder or the local `COMPOSE_PROJECT_NAME`): the same target lands in the same place from any laptop or CI, and everything per environment finds its things by that name, with no registry of environments.
- Renaming a project, instance or environment makes a new, empty environment; moving the old one by hand is accepted.
- Servers and instance names come from the target (for example `@vm1:eu/prod`, `DEVOPSY_SERVER`, an alias), never from a project's config: one checkout releases to any server.
- A server's own settings are its deploy user's (`releases:`, `snapshots:`), and what a server knows for a project is its targets' variables (`--vars`), what devopsy computes for the target (`--env`, for example its uids) or another project's exports, never a server-wide variable layer: nothing hidden on a host changes what a project sees.
- A rollback's and a restart's steps come from the release's own config on the server, and the image rules run as the server's devopsy (`--images`): a laptop's checkout may be another branch or version, and the server's state is the truth.
- Every check runs before what it protects changes (for example before the upload, before a service stops, before the switch): a failure halfway leaves a state nobody chose.
- Before a release's switch (`make_current`), a drop, a Ctrl-C, a failure or a silence cancels it and nothing live changes; from the switch on it finishes, or fails and brings the previous one back, on its own: a release is the old one or the new one, never half, whatever happens to its operator.
- Nothing from the session stops a release past its switch, its run step included: stopping the step would restart the previous release while the step's compose runs on.
- A sync goes by what its copy wrote, never by the answer the operator sent: an answer can be lost whatever the copy did.
- What a cut-off session leaves is marked (for example pending, fetching, failed, a partial copy), shown by `--releases` and `--status`, and settled by whatever takes the lock next, and a removal resumes where it was cut: a connection, a laptop or CI can vanish at any point, and a server must never need someone to log in and guess.
- A session's end, clean or silent, is noticed on the server within seconds (`--watch-session`, the heartbeat): a dead session must never hold a lock or keep a service down.
- Every wait for a lock or another process is announced and bounded (`lockWait` in a script, `boundedWait` in Go, a lock's file taken through `takeLock`): a silent wait reads as a hang, and an endless one keeps whatever waits from ever running.
- An operator frozen past the quiet time (for example a laptop asleep, Ctrl-Z) is taken for gone and cancels cleanly; that is accepted.
- Before 1.0.0 anything may change when the change is better in the long run, the basics included (for example project discovery, `.env` loading, `commands/`, passing the rest to compose): one person uses devopsy and runs every server, and 1.0.0 is when compatibility is promised.
- Every server runs the Docker floor (`dockerFloors`, the containerd image store, buildx 0.33.0 and compose 2.39.3), read by one helper (`floorMissed`) and refused with words before anything changes, never worked around: a server runs Docker as devopsy-server installs it, on its containerd image store.
- No migration code: older files and syntax just stop working, a breaking change is marked (`feat!`, `fix!`), and a new feature means upgrading the servers.

## Conventions

### Output

- stdout is the result (for example compose's output, help, `--env`, `--vars get`, `--export`) and stderr everything devopsy says (for example progress, errors, prompts, the scripts' lines): pipes stay clean.
- Everything devopsy says, on the operator's machine or on a server, goes through `internal/report`, never a `"devopsy: "` literal, a stderr `Fprint` of its own or a message's `report.Lines` written by the caller (`TestNothingSaysAround`, help and a script's framed lines excepted): a line said around it misses the format, the level, its color and the session's proof, and the format changes in one place.
- A line devopsy says in a session carries the session's proof, put by the one writer on the session's stderr (`errOut`, a `report.Prover`) or a script's `framedLines`, never by a caller (internals/sessions.md).
- A devopsy that reads another's lines (for example a session's, a child's through the push, a root run's, a held answer) tells devopsy's and their markers by their proof (`report.ProofReader`, `Call.Marks`), never by `report.Prefix` or a marker's words: a build, a step or a container prints those words too.
- Each line starts with `devopsy: ` (`report.Prefix`) and its level's tag (none for info, `warning: `, `error: `, `debug: ` at `-v`, `trace: ` at `-vv`), with details, hints and fixes on `devopsy: | ` lines and a command to copy after `$ `, so each line says by itself that it is devopsy's among compose's and Docker's output.
- A command offered is a `report.Remedy`, never a `$ ` written by hand (`TestNothingSaysAround`) nor a command written into a message, a detail or a remedy's text (`TestScriptsOfferCommandsAsRemedies`), a flag named alone staying words: a fix (`report.Fix`), a way out of what a warning or an error says is wrong, under `to fix it:` and numbered when several, or a hint (`report.Hint`), a command worth knowing (for example one that shows more, or undoes a state a warning names that may be intended), shown in order after the fixes (`report.RemedyLines`), wherever a caller puts it.
- A message for a server's admin carries a code (`report.Code`, in `report.Codes` and `docs/codes.md`), its first line the code and its description (`Code.Msg`), with the admin's fix, and for a reader who can only pass it on the detail naming the code for the admin and no remedy (`SayForAdmin`), both lines built from the registry only (`TestNothingSaysAround`): an admin told a code finds it in their own output and the docs.
- A fix for a server's setup says what to set there in its text, with its topic's command (`howto.Command`, `devopsy --server-setup-howto <topic>`) when the steps are several, never a doc path or a tool that sets it (for example devopsy-server's setup script): a server set up another way has no such tool to rerun, and the command prints the steps wherever it is copied.
- `error` means the command fails; anything that goes on is a `warning`.
- A refusal says one error, the check's own, and the outcome after it as info (`saidOutcome` and `not_live ... said` in a script, `saidAbove` in Go): a second error repeats the failure without its cause.
- devopsy's own failure exits 1 where it happens, in Go or a script.
- A code read only between devopsy's own pieces is a named constant on both sides, undocumented (for example `remote.ImagesRebuildExit`, `remote.RootPutRefused`).
- A code of devopsy's own that reaches the operator is one `docs/local.md` names, for its one case (for example 75 only for a wait its site marks as coming before anything changed, `lockGaveUp`).
- The caller writes the words (lowercase after the prefix, names keeping their case, no final period, one message with its details rather than sentences in a row) and `report` everything else, never rewriting them.
- Go text says the machine devopsy runs from against a server, the operator, by a form of `vocab.Operator` spliced where it is written (for example `"run it " + vocab.Operator.From + ", by this server's address:"`), never by its words, and a doc writes the form out; neither says a retired word (for example "locally", "your machine"), which `TestVocabulary` fails: a term reworded is one edit in `internal/vocab`, and the test finds what the rename missed.
- A message is found from its output by its words apart from a term's, or by the term's words, which lead to its form in `internal/vocab` and from there to every message that uses it.
- Details and remedies travel through wrapping in a `report.Failure`, said with the error whole at any level (`report.Fail(err, more...)`, `report.SayErr`, `failErr`) or as a detail in its words (`Logger.Words`), never by its text alone (`TestErrorsSaidWhole`), and a command adds only the remedies it alone knows.
- Prompts (`Logger.Confirm`, `Input`, `ConfirmName`) run only at a terminal; without one the command fails, its fix its own command with `--yes` (`yesFix`, never a session's outer one), a start of an id made whole (`commandWith`).
- A word to type names what it is and comes last, before the answer (`typed`, for example `to go on, type this server's hostname, vm1:`): a word alone reads as a token, not as the name it proves.
- A server script says things through the hidden `devopsy --say <level> <message> [<detail>...] [--fix|--hint <text> [<command>...]]...` (its remedies through `sayRemedies`), and prints the lines `report` builds (`echoLine`, remedies included) only where it cannot rely on the server's devopsy (`basePrelude`'s checks, the `--ssh-keys` scripts).
- `--say` fails when its write fails, as `echo` does: a release's script relies on that before its switch.
- A stretch likely to take long (for example a fetch, a copy, a lock wait) says its time on a new line once it went through, never on a failure, through `report.Timer` in Go and `sayTook` in a script: a line the code or a test matches stops matching with a time on it.
- A session's script, and an argument of several lines in the "running" notice, show only at `-vv`; below it the notice counts the argument's lines (`Plan.running`).
- A hint, and a message naming the environment typed, names its address as typed (`targetRef`, for example `@prod` with its server from `DEVOPSY_SERVER`): the command works when copied where it was typed.
- An environment devopsy resolved itself (for example a parent) is named by its resolved address.
- A hint to release, roll back, sync or restore names an alias without `source:` by its resolved address (`remote.HintAddress`): such an alias cannot release.
- A devopsy on a server takes both forms of the address from its session when the session is on the release it runs in, by compose name, or when it runs in none, else from its release's `DEVOPSY_TARGET` (`sessionHint`, `remote.Session.In`): a session opened on another environment (a shell that changed directory) would name that one.
- A command offered that takes a value devopsy cannot know (for example an address no session carries, a file only its reader names) holds a placeholder there, one lowercase word in braces, which its text names (`report.Offer`, `report.Placeholders`, a server's command by `remote.ServerCommand`), and none where the value is known: copied, `<x>` is a redirection, `[x]` a glob, and words or arguments alone fail.
- An address holding a brace is a usage error naming the placeholder and what goes in its place (`braceError`): copied unchanged, a placeholder would reach ssh as a host.
- A hint on a server to run again what failed gives the operator's command from the session (`remote.CommandEnv`).
- An address holding an IPv6 address in brackets is quoted in every line devopsy says or prints (`report.Copyable`, run by `report.Lines`, `echoLine` and `--status`): zsh takes an unquoted `[...]` for a glob and refuses the command.
- A control character, a bidi control, or a byte that is no UTF-8 shows escaped (`\x1b`) in every line devopsy says or prints, by the same `report.Copyable`, and at a terminal outside a UTF-8 locale every byte from 0x80 up too (`report.speak`, `report.Stream`), and a path in an offered command is quoted when a shell would read it (`remote.QuoteWord`): a name another user chose (a project user's directory, its `current` link) reaches an admin's terminal.
- Every column devopsy prints (for example a report, a list, help, `--debug`) is laid out by `internal/layout`, never padded, measured or wrapped by hand (`TestColumnsThroughLayout`): a column laid out by hand drifts from the others and misses their fixes.
- Color only at a terminal without `NO_COLOR`, or when forced (`cli.ColorForced`).
- A line's color comes from how it starts, never from its words or the caller (devopsy's own and a server's proven lines by `report.PaintOwn`, errors red, warnings yellow, info cyan, debug and trace dim, a `$ ` command bold; a server's other rows by `report.PaintOther` alone, compose's done steps green and steps on the way dim), and another tool's lines stay as they are: a word like `error` in an app's log line is no failure, so a failure is said as an `error` to show red.
- At a terminal, in a session devopsy drives, every row through a server's session starts with its mark, `@<alias or host>: `, or `devopsy@<alias or host>: ` for a line that server's devopsy proved (`remote.Show`, `report.Stream`, internals/sessions.md), the operator's own ssh's rows for it included (for example a timeout), never placed by its words: a row with no mark is the operator's own devopsy's, and a server's command is as trusted as that server.
- Every session but a `-t` one writes to the operator's terminal through a stream, given nothing or the terminal's file itself (`remote.sessionWriters`): a terminal handed on as a writer would show the server's bytes unmarked.
- Another machine's words within devopsy's own message are kept on one line (`oneLine` in `cmd/devopsy`): a row of their own would read as a line of devopsy's.
- A pipe gets a server's bytes as they came, painted alone with color forced (`report.Painted`): a dump on a target's stdout lands as it was.
- Help is colored by its layout (`style.help` in `cmd/devopsy/style.go`), a heading ending with `:` and an entry starting with two to seven spaces, `@t` magenta and `@s` yellow: help laid out otherwise loses its color.
- devopsy never exports `FORCE_COLOR`, and passes color to its devopsy on a server as `DEVOPSY_INTERNAL_COLOR` (`remote.ColorEnv`, exported when `remote.Color` is set): in a session every tool would color what the scripts capture.
- `DEVOPSY_INTERNAL_*` variables are devopsy talking to devopsy, never documented and free to change; settings people set and what projects read keep plain `DEVOPSY_*` names.

### Flags and commands

- Every flag is one entry in `cli.Flags`, by task group, with its scope (`Local`, `[@t]`, `@t`, `@s`, `[@s]`) and description: help, completion, `RemoteOnly` and `ServerScope` all come from it, so they never disagree.
- A flag that differs without a target and on a server (for example `--upgrade`) has one entry per scope.
- Help lines fit 80 columns (`TestUsage`).
- A flag needs an environment, unless `cli.ServerScope` lists it (for example `--shell-host`, `--server-info`, `--upgrade`), which needs only a server (`remote.ServerTarget`): server tasks work before any project is released there.
- An unknown flag alone is an error naming the nearest flag (`cli.LoneUnknownFlag`, in `Build` and in `runRemote` before connecting); arguments that start with a flag and go on (for example `--profile x up`) go to compose unchecked.
- A usage error (a word a flag does not take or lacks, a flag or a word devopsy does not know, an address missing) exits 2 (`cli.UsageCode`) before anything runs and names that word, under it the flag's usage from its help, which every flag in `cli.Flags` has (`cli.UsageError`, `TestEveryFlagHasHelp`), typed at its site only for a hidden flag, which has none: a script tells it from a command that ran and failed, which exits 1.
- The bare help is devopsy's own; compose's is `devopsy -- --help` and `devopsy <command> --help`.
- `[@<target>] <flag> --help` only prints help, and so does a `--help` after the flag's later words up to a `--` when they are all devopsy's own, never after words a flag hands to another program (`Flag.Passes`, `--shell`'s command), checked once before anything the flag checks (`cli.HelpAsked`, `printFlagHelp`, `cli.RemoteCommandHelp`), a target resolved leniently (`DescribeTarget`): help never needs a target, a project or a server.
- A project command says where it runs (`## Run: local|target`, `## Needs: target|server`, `cli.CommandRun`), checked in `Build`, in `runRemote` before connecting and on release steps (`checkStepScopes`).
- Whether a command runs in a release is decided by its directory (`cli.InRelease`, `devopsy-target.env` beside its `code/`), never by a variable: a shell on the server or a plain `ssh` has none, and a variable would reach every child.
- A `Needs:` command runs on the operator's machine, in its project (`runAddressed`), with the address as typed in `DEVOPSY_COMMAND_TARGET` for that command only (passed as `DEVOPSY_INTERNAL_COMMAND_TARGET`) and never the target's variables, and calls devopsy with the address: an outer command's address must never reach an inner one.

### Secrets

- A secret is only what `secrets:` in `config.yaml` names (names, `*` patterns), whatever set the value, never guessed from names: a guess masks the wrong values and misses others.
- Values go through `cli.Secrets`, `Value` in listings (`***`, `--show` unmasks) and `Mask` in messages (values of 8 characters or more).
- A secret-like name `secrets:` does not cover (`secretLike`) only asks, before `--release` and on `--vars set`, and `public:` lets it through; without a terminal it fails, and so does `--release --yes`.

### Code

- Linux and macOS only; few dependencies, the standard library first.
- `cli.Build` decides what to run and returns a `Plan`, running only helpers (for example the `env` capability) and never the command, which `cmd/devopsy`'s main executes.
- Scripts run on servers are POSIX `sh` (dash) with GNU coreutils (for example `mv -T`), checked with `sh -n` in the tests; `install.sh` runs in dash and busybox ash too.
- A process or group devopsy ends that may run a trap or still write (for example a vet, a data hook and what it left, an import) gets SIGTERM, then SIGKILL to what is left once one grace passed since that first SIGTERM (`ending`, started by `exec.Cmd`'s `Cancel` when a context ends it), a zombie counted as ended: a SIGKILL alone runs no trap, a second grace outlasts the bound of whatever waits on it, and a zombie nothing reaps (a container's init) would hold the wait to its grace.
- `--debug` traces the loading itself (for example `Target.From`, `EnvDef`), never a second implementation of it, and a new source of variables records its definitions too: a second implementation shows what the real loading does not do.
- `README.md` and `docs/` are what users see, so a change to behavior changes the doc that covers it (each area's line names it) in the same commit, and `internal/skill/SKILL.md` and the schemas (`--debug schema`, `TestSchemas`) with it when a flag, a label or a config key changes.

## Checks

- Unit tests are Go tests, and `cmd/devopsy` and `internal/remote` also run the server scripts against a fake `docker` and `ssh` (`fakeBin`): a script bug shows in seconds there, in minutes end to end.
- Run the checks on Linux in Docker as a plain user, what servers run and how CI runs them, since macOS hides differences that matter (internals/gotchas.md) and runs them slower, and root passes what fails for any other user, as GitHub's runner's user (uid 1001, in a `docker` group), since a test can pass at one uid and fail at another; the caches keep reruns fast:

```sh
docker run --rm -v "$PWD:/src:ro" -w /src -e GOFLAGS=-buildvcs=false \
  -v devopsy-gocache-runner1001:/home/runner/.cache -v devopsy-gomod:/go/pkg/mod \
  golang:1.26-trixie sh -c 'groupadd docker && useradd -u 1001 -G docker runner &&
  chown runner /home/runner /home/runner/.cache && go mod download &&
  HOME=/home/runner setpriv --reuid runner --regid runner --init-groups sh -c "
  go vet ./... &&
  go test -count=1 -parallel 16 ./cmd/devopsy ./internal/remote ./internal/layout &&
  go test -count=1 -race \$(go list ./... | grep -v -e /cmd/devopsy -e /internal/remote -e /internal/layout -e /e2e)"'
docker run --rm -v "$PWD:/mnt" -w /mnt koalaman/shellcheck:stable -s sh install.sh scripts/release-header scripts/test-times scripts/test-shard scripts/check
```

- `scripts/check` runs the checks by tier: `affected`, the default, while building and before each commit, runs the tests whose names match the branch's changed files, and the patterns given as arguments; `full`, the command above, for a change every script test shares (a TestMain, the fakes, `internal/report`, `internal/testfile`, the scripts' prelude) and before a release; `macos`; `e2e`; the last three take one lock for the machine.
- CI (`ci.yml`) runs them on every pushed branch, on Linux (with zsh and fish for completion, the race detector and shellcheck) and on macOS, `cmd/devopsy` as shares of its tests (`scripts/test-shard`), each job's times in its summary and an artifact (`scripts/test-times`).
- `ci.yml` is the one definition of the suite, and every other workflow that tests the code calls it (`workflow_call`, as `release.yml` does) rather than run tests of its own: a copy falls behind when the suite's jobs change.
- macOS, where owners are never checked and there is no GNU `tail`, runs on this machine only to debug a failure CI found there, alone (`scripts/check macos`).
- `TestActivationCuts` (`DEVOPSY_TEST_CUTS=1`, on Linux, nightly in `e2e.yml` as two shares side by side, `DEVOPSY_TEST_CUTS=<k>/<n>`) runs for a change to an activation's order or failure paths on GitHub, started on the branch (`gh workflow run e2e.yml --ref <branch>`): it cuts each docker call in turn, too slow for every run.
- `TestBuildxSaysARegistrysWords` (`DEVOPSY_TEST_BUILDX=1`, nightly in `e2e.yml`) runs by hand for a change to how the door reads buildx's words (`refusalFrame`), and every test gated on a `DEVOPSY_TEST_*` variable runs in a workflow (`TestEveryGatedTestRunsInAWorkflow`): a gate no workflow sets is a test that never runs.
- A fake user in a test has a uid no login has, 61000 and up, or the running user's own (`loginLine`), never one in the login range (`TestFakeUsersOwnNoLoginUID`): a machine's real user there makes a test pass on one machine and fail on another.
- A test writes a file it then runs through `testfile.Write`, or a helper on it (`write`), never `os.WriteFile`: a parallel test's fork can leave the file busy, and its first call fails (`TestWrittenFakeRunsBesideForks`, `DEVOPSY_TEST_FORKS=1`, nightly in `e2e.yml`).
- End to end (`e2e/`, build tag `e2e`) runs servers in Docker: `go test -tags e2e -count=1 -v -timeout 40m ./e2e` runs the suite on four lanes, `-run '^TestName$'` one test; on this machine only the tests of what a change touched run, chosen by their names (`scripts/check e2e -run <pattern>`), and the whole suite on GitHub, started on the branch for a big change before its merge (`gh workflow run e2e.yml --ref <branch>`) and nightly; read `internals/e2e.md` before writing or changing one.
- Never sleep for something to happen: poll for it (`eventually` in `e2e/`, 250 ms; a loop on the file or the state in a unit test), so a test takes as long as the behavior, not the worst case.
- A wait the heartbeat or a quiet time bounds is shortened through `DEVOPSY_INTERNAL_HEARTBEAT_EVERY` (`HeartbeatEnv=1` in unit tests, `fast()` and `quiet()` in `e2e/`), never by a constant of the test's own: `E2E_BEAT=5` runs the suite with the real timeouts.
- Extend the fake or the helper that exists (`fakeBin`, the sync tests' docker that remembers stops and starts, `realDevopsy`, `project`, `twoReleases`, `sources.Go` for a test reading the repository's own files) rather than write another, and use small images (`busybox:1.37`) for what only needs to run.
- A way to make the suite faster that checks the same things is taken whatever the task, the one refactor beyond a task that needs no agreement (Refactors): measure it before and after with the same tests passing (`go test -v` results compared, from CI's `scripts/test-times` artifacts rather than a machine other work loads), and record it in `internals/checks.history.md`.
- A unit test starts with `t.Parallel()` and owns everything it changes (a `t.TempDir()`, the command's `Env`, a root or a fake passed as an argument); `TestTestsParallel` (`internal/report`) fails one that neither starts so nor says why not, and a parallel one that assigns a package-level variable.
- A test that sets the environment (`t.Setenv`) or a package-level variable (a function swapped for a fake, `ComposeConfig`, `ComposeCommands`) is serial, with a `// Not parallel: <what it sets>` line in its doc comment; better than a serial test, what it changes becomes an argument (`TestVarsScripts` takes its release root), and a helper that sets either makes every caller serial, so helpers take what they change as parameters.
- Code that changes the environment for good (the door's `doorEnvironment`) is tested through the binary, never in process: `TestMain` fails a run that leaves the environment changed, since every parallel test after it would lose its `TMPDIR`.
- A fake that parallel tests share takes a mutex (`baseMu`) or is written once per test binary and read-only (`fakeBin`, `varsBin`, `syncBinOnce`'s, hard-linked into each sync setup's bin); a test that changes a fake has its own in its `t.TempDir()`, replacing a linked one with `replaceFake`, never writing into it.
- A fake a test holds (`FAKE_SLOW_TAR`, the `FAKE_*_WAIT`s) is let go (`<file>.go`) as soon as the test has what it held it for, never left to its own bound, and a run where a wait reached its bound fails (`testfile.BoundsReached` in `TestMain`): what waits on it waits 20 seconds a call.
- A fake's wait that only its test ends (a hold, a session's loss, a lock let go, a process the test kills itself) goes through `testfile.Waits` (`waitFor`, `waitGone`, `waitEnd`), never a loop or a long sleep of its own (`TestFakesWaitThroughWaits`): it ends with its test's directory and with its test binary, killed or timed out included, which otherwise leaves it and everything waiting on it (a server's script, its session, devopsy) running for good.
- A wait for what the test then acts on (a hook started, a lock waited for) polls bounded by `startWait`, a minute; a wait for what the test checks (an import ended within 10 s of the signal) keeps its own bound, the behavior's, never `startWait` and never longer because a run was slow; one that fails under the parallel load goes serial (`// Not parallel: it checks <the latency>`).
- The race detector runs in CI over the packages that test in process (all but `cmd/devopsy`, `internal/remote`, `e2e` and those with no concurrency), which run only under it, never also without it (keep it so), the same tests; under it the script tests of `cmd/devopsy` and `internal/remote` fail on time, not on a race, so run it there only for a change to their in-process code and read only its race reports.
- A package with no concurrency (for example `internal/layout`) runs without the race detector, in the first `go test` line, and keeps no go statement, channel or `sync` (`TestRaceFreePackagesHaveNoConcurrency`): there is nothing for it to find, and it slows such a package several times over.
- To see where a package's time goes: `go test -count=1 -v ./cmd/devopsy | grep -- '^--- ' | sort -t'(' -k2 -rn | head -20`.

## Releasing devopsy

- Tag `vX.Y.Z` on `main` and push the tag: the release workflow (`release.yml`) checks `UPGRADE-NEXT.md`, runs `ci.yml`'s jobs on the tag, macOS's included, and once they all pass GoReleaser (`.goreleaser.yaml`) publishes the binaries and `checksums.txt`.
- A change that needs a manual step before or after upgrading (for example a config key to rewrite, a package to install, `--project-users add` again) writes that step in `UPGRADE-NEXT.md` in the commit that makes it, and a change of behavior alone (for example an exit code, a message, a new refusal) writes none: the file is the whole "Before you upgrade" section the next release opens with (`scripts/release-header`, `release.yml`), the changelog lists only commit subjects, and a server upgraded without the step breaks.
- Every change keeps `UPGRADE-NEXT.md` one section in order, merging its step into an earlier one on the same thing (for example a setting, a server or a command) and removing a step it makes needless: an admin reads it once, before upgrading.
- A branch rebased across a release keeps in `UPGRADE-NEXT.md` only the steps of changes that release did not carry.
- Whoever tags a release empties `UPGRADE-NEXT.md` in a `docs:` commit of its own once GoReleaser published it, and keeps it when the release failed: the release workflow refuses a tag whose file still holds the published release's steps.
- A security fix on the operator's side raises `matchFloor` (`cmd/devopsy/update.go`) to the release that carries it: `--match-server-version` would otherwise go back to one without it when a server answers so.
- `scripts/devopsy` runs devopsy built from the checkout, uncommitted changes included, for trying a change by hand.

## Areas

Each area is read when its line says so; its history, `internals/<area>.history.md`, as Workflow's Docs says. The root's own sections have `internals/principles.history.md`, `internals/conventions.history.md`, `internals/checks.history.md` and `internals/releasing.history.md`.

- `internals/config.md`: the config files and `defaults:`, `.env` loading and project commands, addresses, patterns, aliases, instances, `parent:`'s resolution, a server's release settings, secrets on a server (`internal/remote/config.go`, `schema.go`, `internal/cli/cli.go`, `project.go`, `env.go`, `commands.go`, `commandrun.go`, `envtrace.go`, `cmd/devopsy/init.go`, `environments.go`); its user docs `docs/config.md`, `docs/local.md`; read when a task touches a config key, an address, a project command's scope or how variables load.
- `internals/releases.md`: the feature gate, release steps, the upload, the activation's order and failure paths, the release on disk and `devopsy-target.env`, `--vars` on a server, the release and image locks (`cmd/devopsy/remote.go`, `release_local.go`, `varsources.go`, `internal/remote/remote.go`, `shell.go`, `upload.go`, `pack.go`, `activate.go`, `features.go`, `vars.go`, `internal/cli/networks.go`, `missingvars.go`); its user docs `docs/releases.md`, `docs/servers.md`, `docs/config.md`; read when a task touches a release script, a step, an activation check, a lock, a named feature or `--vars`.
- `internals/sessions.md`: the `-T` session, the operator's terminal writer, the watcher, the heartbeat and quiet times, Ctrl-C, the traps, a cut activation's mark, exit 255, the output past the switch, and the line a silent session gets (`cmd/devopsy/watch.go`, `heartbeat.go`, `silence.go`, `internal/remote/heartbeat.go`, `marker.go`, `internal/report/silence.go`, and `watchSession`, `followOutput` and `NoExit255` in `internal/remote/activate.go`, `Call.Run` in `ssh.go`, the traps in `activate.go`); its user doc `docs/releases.md`; read when a task touches what happens when the operator drops, interrupts or is killed, a script's traps, a failure path after the switch, how a server's bytes reach the operator's terminal, or what is said when they stop.
- `internals/logs.md`: the session's and the server's release logs and how `--log` joins them (`cmd/devopsy/releaselog.go`, `LogSaveScript`, `LogReadScript`); its user doc `docs/releases.md`; read when a task touches what is logged or `--log`.
- `internals/images.md`: what a release fetches, lists, bookmarks, holds, restores and removes, data versions and a copy that lands (`internal/images/`, `cmd/devopsy/images.go`, `releaseImages` and `fetch_images` in `internal/remote/imagelock.go`); its user doc `docs/images.md`; read when a task touches a fetch, a rollback's or restart's images, bookmarks, pruning or `--images`.
- `internals/reload.md`: `--reload`, the `reload:` step, `--check-images` and what `--vars set` says applies a change (`cmd/devopsy/reload.go`, `checkimages.go`, `internal/remote/reload.go`, `internal/images/reload.go`); its user doc `docs/releases.md`; read when a task touches a reload, the images check or a rebuild in a rollback or restart.
- `internals/data.md`: `.devopsy/mnt`, the owner label and where owners are applied, the mounts check and the start gate, the util image, devopsy's containers and their labels, `--destroy`, leftover levels, `--releases remove` (`cmd/devopsy/mnt.go`, `writers.go`, `releases.go`, `cli.MntOwners` and `cli.CheckMounts` in `internal/cli/sync.go`, `cmd/devopsy/utilimage.go`, `DestroyScript`, `LeftoverScript`, `ReleasesRemoveScript`); its user doc `docs/data.md`; read when a task touches bind mounts, owners, what refuses a release for its mounts, the util image, a container devopsy starts, or what removes an environment or a release.
- `internals/data-labels.md`: the `devopsy.data*` labels, their values and errors, entries, named volumes and their names, the stop set and dependents (`internal/cli/sync.go`, `cmd/devopsy/volumes.go`); its user doc `docs/data.md`; read when a copy (a sync, `--export`, `--import`, a snapshot) reads labels or stops a service.
- `internals/syncs.md`: parents, the holder and the push, the gate, the record and the mark, settle, the child guard, the data images taken with the data, streams, the rsync and reflink copies, SSH across servers, `--reset` (`cmd/devopsy/sync.go`, `syncpush.go`, `synccopy.go`, `syncchild.go`, `childlist.go`, `datahook.go`, `serverio.go`, `record.go`, `services.go`, `writers.go`, `clone.go`, `internal/remote/sync.go`, `internal/images/sync.go`); its user doc `docs/syncs.md`; read when a task touches a child environment, `--sync`, a release that syncs or `--reset`.
- `internals/inherit.md`: `inherit.env`, the pending files of a re-sync, `--inherit` (`cmd/devopsy/parentenv.go`, the scripts in `internal/remote/vars.go`); its user docs `docs/syncs.md`, `docs/config.md`; read when a task touches a child's variables or `inherit:`.
- `internals/export-import.md`: one service's data to stdout or from stdin, the tar's checks and extraction (which snapshots reuse), the import's mark, record and first write, `--resolved`, the images an export carries (`cmd/devopsy/data.go`, `export.go`, `import.go`, `spool.go`, `tarcheck.go`, `extract.go`, `data_operator.go`, `writers.go`, `ExportScript`, `ImportScript`, `ResolvedScript` in `internal/remote/sync.go`, `ImportLanding`, `ResolvedLanding` in `internal/images/sync.go`); its user doc `docs/data.md`; read when a task touches `--export`, `--import`, a tar of data or an import's mark.
- `internals/snapshots.md`: takes (reflinks, mirrors), full and `--no-code` restores, the restore mark, their export and import, pruning and release snapshots (`cmd/devopsy/snapshot.go`, `snapshot_restore.go`, `snapshot_prune.go`, `snapshot_operator.go`, `clone.go`, `internal/remote/snapshot.go`, `RestoreScript`); its user doc `docs/snapshots.md`; read when a task touches `--snapshot`, `--snapshots`, `--snapshot-step`, the restore mark or the `snapshot` record lines.
- `internals/roles.md`: the `devopsy.role`, `devopsy.export.*` and `devopsy.import.*` labels and `--prepare-release` (`internal/cli/roles.go`); its user doc `docs/roles.md`; read when a task touches roles, imports or `--debug imports`.
- `internals/activity.md`: the server's activity log, its lines and kinds, the op through sessions, the writer, an operation's record, its end and the sweep, its setup item and rotation, `--activity` (`internal/activity/`, `cmd/devopsy/activity.go`, `activity_write.go`, `activity_view.go`, `internal/remote/activityscript.go`, `internal/setup/activity.go`, `ActivityRootScript`); its user doc `docs/activity.md`; read when a task writes a line, adds a kind, changes how a release script exits, or touches the log's file, its rotation or `--activity`.
- `internals/other.md`: `--status`, `--server-info`, `--gc`, `--ssh-keys`, completion, the agent skill, capabilities and the `env` capability, `--probe`, the SSH sessions' options, `--context-hash`, `--upgrade` and `--match-server-version` (`cmd/devopsy/status.go`, `serverinfo.go`, `serverfacts.go`, `serverenvs.go`, `gc.go`, `sshkeys.go`, `probe.go`, `update.go`, `skill.go`, `internal/complete/`, `internal/skill/`, `internal/probe/`, `internal/update/`, `internal/cli/contexthash.go`, `capabilities.go`); its user docs `docs/servers.md`, `docs/local.md`, `docs/capabilities.md`, `docs/agents.md`, `docs/roles.md`; read when a task touches one of them.
- `internals/door.md`: a project user with no Docker socket, what it may ask the deploy user through sudo, the rules on a rendered compose file, the requests, what a root container may hold, `door:` in a server's config (`internal/door/`, `cmd/devopsy/door*.go`, `enduser.go`, `projectusers.go`, `projectids.go`, `synckeys.go`, `authorizedkeys.go`, `utilscripts.go`, `internal/remote/door.go`, `projectusers.go`, `firewall.go`, `keys.go`); its user doc `docs/project-users.md`; read when a task touches any of them, adds a Docker call to devopsy, or a key a compose file may use.
- `internals/uids.md`: the uids containers run as, owners and their names, the ranges and the hash, claims and their lock, start locks, `DEVOPSY_UID` and `DEVOPSY_PROJECT_UID` (`internal/uids/`, `internal/cli/uids.go`, `cmd/devopsy/uids.go`); its user docs `docs/config.md`, `docs/local.md`; read when a task touches a container's uid, a claim or a start lock.
- `internals/server-setup.md`: `--server-setup`, its items and their states, `daemon.json`'s merge and `server.yaml`, the deploy user's record and who a session may run as, the metadata firewall on every server, the root runs on a host, restarting Docker, `--reboot`, `--project-users setup`, `--server-setup-howto`'s topics (`internal/setup/`, `internal/howto/`, `cmd/devopsy/serversetup.go`, `serversetup_step.go`, `deployuser.go`, `projectusers_setup.go`, `firewallcheck.go`, `hostroot.go`, `holdserver.go`, `reboot.go`, `howto.go`, `internal/remote/serversetup.go`, `projectusers_setup.go`, `reboot.go`); its user docs `docs/servers.md`, `docs/project-users.md`, `docs/server-setup-howto.md`, `docs/codes.md`, `docs/releases.md`; read when a task touches what devopsy sets up on a server or runs as root there, who a session runs as, a reboot, or the steps it prints for what it does not.
- `internals/gotchas.md`: findings about Compose, Docker's containerd store, GitHub, OrbStack and macOS that belong to no area; read when one of them behaves oddly.
- `internals/e2e.md`: the end-to-end suite's setup, lanes and how to write a test (`e2e/`, its `doc.go` and `main_test.go`, `.github/workflows/e2e.yml`), its history in `internals/checks.history.md`; read before writing or changing one.
