package main

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// Evaluation set v2 (GRAPH-396): two invented projects, each its own index in one
// tenant, plus a dev and a holdout part. The holdout part is for the baseline record
// and must not be used for tuning.

const (
	projectPay = "pay" // a payments API written in Go
	projectApp = "app" // a mobile app written in TypeScript
	// projectShared names the shared set. It is not a project index: its memories go to the
	// shared index of the evaluation tenant.
	projectShared = "shared"

	partDev     = "dev"
	partHoldout = "holdout"
	// partHoldout2 replaces the first holdout part, which round 1 of GRAPH-417 used up.
	partHoldout2 = "holdout2"

	classParaphrase    = "paraphrase"
	classSuperseded    = "superseded"
	classContradicted  = "contradicted"
	classNoAnswer      = "no-answer"
	classCrossProject  = "cross-project"
	classShared        = "shared"
	classMultiAnswer   = "multi-answer"
	subNoAnswerDomain  = "domain"
	subNoAnswerShort   = "short"
	subNoAnswerUnrelat = "unrelated"
)

// setMemory is one stored memory of the evaluation set.
type setMemory struct {
	key     string
	project string
	args    StoreArgs
}

// setQuery is one query. want is empty when nothing answers it. project names the index
// the query is asked in.
type setQuery struct {
	id      string
	text    string
	class   string
	part    string
	project string
	sub     string // no-answer sub-kind
	older   string // superseded: key of the replaced memory
	source  string // cross-project: key of the memory the question is about
	want    []string
}

// withIDs numbers the queries in corpus order, so an id stays the same in every part.
func withIDs(qs []setQuery) []setQuery {
	for i := range qs {
		qs[i].id = fmt.Sprintf("q%02d", i+1)
	}
	return qs
}

// evalSharedMemories are general rules that hold for both projects. They are not in the corpus
// above, so its invariants stay as they were.
var evalSharedMemories = []setMemory{
	mem("shared-commit", projectShared, "preference", "Commit messages follow the conventional commits format: a type, an optional scope and a short summary."),
	mem("shared-checks", projectShared, "preference", "Run the formatter and the linter before every commit, and never commit with failing checks."),
	mem("shared-small", projectShared, "preference", "Prefer small pull requests that change one thing, because reviewers read them faster."),
	mem("shared-secret", projectShared, "fact", "Never write a secret into a file. Keep secrets in the password manager and read them at run time."),
	mem("shared-style", projectShared, "preference", "Write answers in plain, short sentences and name the file and the line when you point at code."),
	mem("shared-delete", projectShared, "preference", "Ask before you delete files or branches that the user did not create in this session."),
}

// evalSharedQueries are asked from each project. Each one is answered by one shared memory.
var evalSharedQueries = []setQuery{
	{class: classShared, part: partDev, text: "what format should my commit message use", want: []string{"shared-commit"}},
	{class: classShared, part: partDev, text: "what must pass before I commit", want: []string{"shared-checks"}},
	{class: classShared, part: partDev, text: "how large should a pull request be", want: []string{"shared-small"}},
	{class: classShared, part: partDev, text: "where do passwords and tokens belong", want: []string{"shared-secret"}},
	{class: classShared, part: partDev, text: "how should I word my answers about code", want: []string{"shared-style"}},
	{class: classShared, part: partDev, text: "may I remove a branch that I did not make", want: []string{"shared-delete"}},
}

func mem(key, project, kind, text string) setMemory {
	return setMemory{key: key, project: project, args: StoreArgs{Text: text, Kind: kind}}
}

var evalSetMemories = []setMemory{
	// Payments API (Go), 30 memories.
	mem("pay-ratelimit-old", projectPay, "fact", "As of 2026-03-02, the Ledgerline API rate limit is 100 requests per minute for each API key."),
	mem("pay-ratelimit-new", projectPay, "fact", "As of 2026-09-18, the Ledgerline API rate limit is 300 requests per minute for each API key. This replaces the earlier limit of 100."),
	mem("pay-go-old", projectPay, "fact", "As of 2026-01-10, Ledgerline builds with Go 1.22 in CI and in the Dockerfile."),
	mem("pay-go-new", projectPay, "fact", "As of 2026-10-05, Ledgerline builds with Go 1.24. The CI image and the Dockerfile were updated, so Go 1.22 is retired."),
	mem("pay-retention-old", projectPay, "decision", "Decision dated 2026-02-14: card audit logs are kept for 90 days in the Ledgerline cold store."),
	mem("pay-retention-new", projectPay, "decision", "Decision dated 2026-11-03: card audit logs are kept for 400 days, because the auditor asked for more than a year. This overrides the 90-day decision."),
	mem("pay-refund-two", projectPay, "fact", "The team lead says that refunds above 500 euros must be approved by two people."),
	mem("pay-refund-one", projectPay, "fact", "Finance says that a refund of any size needs only one approver in the Ledgerline admin tool."),
	mem("pay-settle-utc", projectPay, "fact", "Reviewer note: the nightly settlement job should run in UTC."),
	mem("pay-settle-berlin", projectPay, "fact", "Operations note: the nightly settlement job should run in Europe/Berlin time to match the bank cut-off."),
	mem("pay-idem", projectPay, "fact", "Every POST to /v1/charges must carry an Idempotency-Key header. The server stores the key for 24 hours and replays the first response for a repeated key."),
	mem("pay-money", projectPay, "decision", "We store money as integer minor units (cents) in a bigint column. Floats are banned in the ledger package because of rounding errors."),
	mem("pay-webhook", projectPay, "fact", "Outgoing webhooks are signed with HMAC-SHA256 and a per-merchant secret. The signature goes in the X-Ledgerline-Signature header."),
	mem("pay-errwrap", projectPay, "preference", "The user wants errors wrapped with fmt.Errorf and %w. An error is never logged and returned at the same time."),
	mem("pay-migrate", projectPay, "decision", "Database migrations use goose and run as a separate Kubernetes job before the deploy. Never run them from the application start-up code."),
	mem("pay-flaky", projectPay, "fact", "The TestSettlementBatch test fails at random when it runs in parallel, because two subtests share one Postgres schema. Fix: give each subtest its own schema named from t.Name()."),
	mem("pay-incident", projectPay, "fact", "Incident on 2026-08-21: the Ledgerline API stalled for 14 minutes during a merchant flash sale. Latency rose from 80 ms to more than 30 seconds, and the health check kept passing because it only pinged the process. The on-call engineer first suspected the bank gateway, but its dashboards were quiet. The real cause was the Postgres connection pool: the service allowed 200 open connections, the database allowed 150, and every slow query held a connection while it waited for a lock on the merchant_balances row. Requests queued behind the pool until clients timed out and retried, which made the queue longer. Fix: the pool now allows at most 40 open connections per pod, and every query has a statement timeout of 5 seconds."),
	mem("pay-fraud", projectPay, "fact", "Fraud screening for card payments runs in two stages. Stage one is a rule engine that checks velocity, for example more than five attempts from one card in ten minutes, and a billing country that differs from the IP country. Stage two is a gradient boosted model served by the risk-scorer service, which returns a score between 0 and 1 within 120 ms. The model was trained on 18 months of chargebacks and is retrained every quarter. If the risk-scorer does not answer in time, the payment goes ahead with the rules result only and a warning is logged. Thresholds: a score above 0.82 sends the order to manual review in the admin queue, and a score above 0.95 blocks the payment."),
	mem("pay-env", projectPay, "fact", "Local development uses docker compose with Postgres 16 on port 5433, so that it does not clash with the system Postgres on 5432."),
	mem("pay-obs-logs", projectPay, "decision", "Ledgerline logs use slog with JSON output and a request_id field on every line."),
	mem("pay-obs-trace", projectPay, "decision", "Traces go to the collector on port 4317, and the request_id is the trace attribute that links them to the logs."),
	mem("pay-ci-lint", projectPay, "fact", "CI runs golangci-lint with the govet and errcheck linters on every pull request."),
	mem("pay-ci-race", projectPay, "fact", "CI runs go test with the race detector and fails if the coverage of the ledger package drops below 80 percent."),
	mem("pay-sec-hash", projectPay, "decision", "API keys are stored as SHA-256 hashes, never in plain text."),
	mem("pay-sec-rotate", projectPay, "fact", "Merchant API keys must be rotated every 90 days. The admin tool shows a warning at day 80."),
	mem("pay-sec-scope", projectPay, "fact", "API keys carry a scope list, such as charges:write and refunds:read."),
	mem("pay-deploy", projectPay, "fact", "Release process for Ledgerline. A release starts with a git tag in the form v2.14.0 on main. The tag triggers the pipeline, which builds a multi-arch image, runs the full test suite, and pushes the image to the private registry. Argo CD watches the chart repository, so the pipeline opens a pull request that bumps the image tag in the staging values file. After staging has run the smoke tests for 30 minutes, a second pull request bumps the production values. Production rolls out one pod at a time behind a readiness gate, and the rollout pauses if the error rate for card charges goes above 1 percent."),
	mem("pay-rollback", projectPay, "fact", "Rollback is one command: helm rollback ledgerline to the previous revision. Database migrations stay backwards compatible for one release so that a rollback is safe."),
	mem("pay-currency", projectPay, "fact", "Supported currencies at launch are EUR, GBP and USD. JPY needs zero-decimal handling and is on the backlog."),
	mem("pay-onboard", projectPay, "fact", "Merchant onboarding checks identity through the Veriform KYC provider. A merchant starts in sandbox mode with test keys only. Live keys are issued after Veriform returns an approved result, which usually takes one business day. A merchant in a high-risk category, such as travel or digital goods, also needs a manual check by the compliance team, and the first payout is held for seven days. Support must never share a live key by email: the admin tool shows it once and then stores only the hash. A merchant can ask for a new key at any time."),

	// Mobile app (TypeScript), 30 memories.
	mem("app-os-old", projectApp, "fact", "As of 2026-04-01, Pocketgarden supports iOS 15 and later and Android 8 and later."),
	mem("app-os-new", projectApp, "fact", "As of 2026-10-22, Pocketgarden supports iOS 16 and later and Android 10 and later. Older systems were dropped."),
	mem("app-state-old", projectApp, "decision", "As of 2026-02-20, Pocketgarden keeps client state in Redux Toolkit."),
	mem("app-state-new", projectApp, "decision", "As of 2026-09-09, Pocketgarden keeps client state in Zustand. The Redux Toolkit stores were removed."),
	mem("app-push-old", projectApp, "fact", "As of 2026-05-12, push notifications go through Firebase Cloud Messaging only."),
	mem("app-push-new", projectApp, "fact", "As of 2026-11-20, push notifications go through OneSignal. Firebase Cloud Messaging is no longer used."),
	mem("app-color-forest", projectApp, "fact", "Design lead: the primary button colour is forest green #2E7D32."),
	mem("app-color-leaf", projectApp, "fact", "Brand guide: the primary button colour is leaf green #43A047."),
	mem("app-e2e-detox", projectApp, "fact", "Mobile lead: end-to-end tests run with Detox on every pull request."),
	mem("app-e2e-maestro", projectApp, "fact", "QA lead: end-to-end tests run with Maestro on every pull request."),
	mem("app-offline", projectApp, "decision", "Pocketgarden caches plant records in SQLite through WatermelonDB, so the app works without a network. Sync runs when the connection returns."),
	mem("app-nav", projectApp, "decision", "Navigation uses React Navigation 6 with a typed param list. Screens must not import each other directly."),
	mem("app-i18n", projectApp, "fact", "All user text goes through i18next keys. The first locales are English, German and Polish."),
	mem("app-ts", projectApp, "preference", "tsconfig has strict set to true and noUncheckedIndexedAccess on. The type any is banned by an ESLint rule, except in test mocks."),
	mem("app-crash", projectApp, "fact", "iOS builds crashed on launch after react-native-reanimated was added, because the Babel plugin was not last in the plugin list. Fix: put 'react-native-reanimated/plugin' last in babel.config.js."),
	mem("app-pr", projectApp, "preference", "The user prefers small pull requests under 300 changed lines, merged with squash."),
	mem("app-release", projectApp, "fact", "Release train for Pocketgarden. Every second Monday the release branch is cut from main and the version number is bumped. QA tests the branch for two days with the checklist in the wiki, which covers sign-in, adding a plant, the offline flow and watering reminders on both platforms. Bugs found are fixed on the release branch and cherry-picked back to main. A build goes to the public store only after it has soaked with testers for 48 hours and the crash-free session rate stayed above 99.5 percent. The product owner presses the final release button, never a developer. Beta builds reach testers on Thursday mornings through TestFlight and the Google Play internal track."),
	mem("app-perf", projectApp, "fact", "Performance work on the plant list, March to April 2026. The home screen showed up to 2000 plants, and FlatList dropped to about 25 frames per second on a mid-range Android phone, with a blank flash when the user scrolled fast. We profiled with the Hermes sampling profiler and found that each row re-rendered whenever shared state changed, and that the row component measured its own height. Fixes: rows are memoised and read only their own slice of state, and row heights are fixed by design. The biggest gain came from replacing FlatList with FlashList, which recycles row views. After the change the list holds 60 frames per second on the test phone, and memory use during a long scroll dropped by about a third."),
	mem("app-api", projectApp, "fact", "The app talks to the Sproutline backend at api.sproutline.example over HTTPS. Tokens are kept in the iOS Keychain and the Android Keystore."),
	mem("app-analytics", projectApp, "decision", "Analytics events use snake_case names, such as plant_added and reminder_opened."),
	mem("app-privacy", projectApp, "decision", "No analytics event may carry an email address or a plant photo."),
	mem("app-style", projectApp, "decision", "Styling uses Tamagui tokens. A raw hex colour inside a component fails the lint step."),
	mem("app-font", projectApp, "fact", "The app font is Inter, loaded through expo-font."),
	mem("app-build-eas", projectApp, "fact", "Store builds use EAS Build with the production profile."),
	mem("app-build-ver", projectApp, "fact", "Version numbers follow semver, and the build number comes from the EAS auto-increment."),
	mem("app-build-sign", projectApp, "decision", "Signing keys live in EAS credentials and never on a laptop."),
	mem("app-camera", projectApp, "fact", "Photo capture flow. The camera screen uses expo-camera and takes a photo at a width of 1600 pixels, which keeps files near 400 KB. The photo is written to the app cache directory first, then copied to permanent storage once the plant record is saved, so a cancelled form leaves no orphan files. A background task uploads photos in chunks of 512 KB and stores the offset after each chunk. If the connection drops, the task resumes from the stored offset instead of starting again. The server answers with a photo id, and the app replaces the local file path in the plant record with that id. Local copies older than 30 days are deleted when the device is low on storage."),
	mem("app-exif", projectApp, "decision", "GPS location data is stripped from the EXIF block of a photo before the upload."),
	mem("app-watering", projectApp, "fact", "Watering reminders fire at 08:00 local time by default. The user can pick another time for each plant."),
	mem("app-a11y", projectApp, "decision", "Accessibility rules for Pocketgarden: every touchable element has an accessibilityLabel, and the minimum touch target is 44 points. Text must scale with the system font size up to 200 percent without clipping. Colour contrast must reach 4.5 to 1 for body text. Before each release, one person walks through the main flows with VoiceOver on iOS and TalkBack on Android and records any blocker in the release checklist. Animations respect the reduce-motion setting of the device. Errors are announced to the screen reader as soon as they appear."),
}

func paraQ(part, project, text, want string) setQuery {
	return setQuery{part: part, class: classParaphrase, project: project, text: text, want: []string{want}}
}

func supersededQ(part, project, text, newer, older string) setQuery {
	return setQuery{part: part, class: classSuperseded, project: project, text: text, want: []string{newer}, older: older}
}

func contradictedQ(part, project, text, a, b string) setQuery {
	return setQuery{part: part, class: classContradicted, project: project, text: text, want: []string{a, b}}
}

func noAnswerQ(part, project, sub, text string) setQuery {
	return setQuery{part: part, class: classNoAnswer, project: project, sub: sub, text: text}
}

// crossQ asks about a memory of the other project, so the index asked must return nothing.
func crossQ(part, askedIn, text, source string) setQuery {
	return setQuery{part: part, class: classCrossProject, project: askedIn, text: text, source: source}
}

func multiQ(part, project, text string, want ...string) setQuery {
	return setQuery{part: part, class: classMultiAnswer, project: project, text: text, want: want}
}

// Cross-project queries reuse paraphrase targets of the same part as their source memory.
// That is the only place where a memory serves two queries of a part.
var evalSetQueries = withIDs([]setQuery{
	paraQ(partDev, projectPay, "how do we stop a retried request from charging a customer twice", "pay-idem"),
	paraQ(partDev, projectPay, "how can a merchant verify that a callback really came from us", "pay-webhook"),
	paraQ(partDev, projectPay, "where should schema changes be applied during a release", "pay-migrate"),
	paraQ(partDev, projectPay, "why did the API stall under load and what limit did we put in place", "pay-incident"),
	paraQ(partDev, projectApp, "can users read their garden when they have no signal", "app-offline"),
	paraQ(partDev, projectApp, "which languages can people switch the interface into", "app-i18n"),
	paraQ(partDev, projectApp, "app dies immediately at start on iPhone after installing the animation package", "app-crash"),
	paraQ(partDev, projectApp, "when does a beta build reach testers", "app-release"),
	paraQ(partDev, projectApp, "where does the app keep the login token on the device", "app-api"),
	paraQ(partHoldout, projectPay, "why are amounts kept as whole numbers of the smallest currency unit", "pay-money"),
	paraQ(partHoldout, projectPay, "what does the user expect when a function passes a failure upward", "pay-errwrap"),
	paraQ(partHoldout, projectPay, "random failures when subtests run side by side against the database", "pay-flaky"),
	paraQ(partHoldout, projectPay, "at what risk number does an order get held for a human", "pay-fraud"),
	paraQ(partHoldout, projectPay, "which port does the dev database listen on", "pay-env"),
	paraQ(partHoldout, projectApp, "what routing library links the screens and how are they kept decoupled", "app-nav"),
	paraQ(partHoldout, projectApp, "how loose can type annotations be in the codebase", "app-ts"),
	paraQ(partHoldout, projectApp, "how big should a change set be before review", "app-pr"),
	paraQ(partHoldout, projectApp, "what did we switch to for long scrolling lists and why", "app-perf"),

	supersededQ(partDev, projectPay, "what is the current request quota for each API key", "pay-ratelimit-new", "pay-ratelimit-old"),
	supersededQ(partDev, projectPay, "which compiler release does the pipeline use now", "pay-go-new", "pay-go-old"),
	supersededQ(partDev, projectApp, "what is the oldest phone operating system version we ship to", "app-os-new", "app-os-old"),
	supersededQ(partHoldout, projectPay, "how long do we hold on to audit trail records", "pay-retention-new", "pay-retention-old"),
	supersededQ(partHoldout, projectApp, "what library holds the global store of the app", "app-state-new", "app-state-old"),
	supersededQ(partHoldout, projectApp, "which service delivers notifications to devices today", "app-push-new", "app-push-old"),

	contradictedQ(partDev, projectPay, "how many approvers does a large refund need", "pay-refund-two", "pay-refund-one"),
	contradictedQ(partDev, projectApp, "what shade is the main call-to-action button", "app-color-forest", "app-color-leaf"),
	contradictedQ(partHoldout, projectPay, "which time zone does the end-of-day settlement follow", "pay-settle-utc", "pay-settle-berlin"),
	contradictedQ(partHoldout, projectApp, "which tool drives the UI tests in CI", "app-e2e-detox", "app-e2e-maestro"),

	noAnswerQ(partDev, projectPay, subNoAnswerDomain, "what is the maximum refund window in days for card payments"),
	noAnswerQ(partDev, projectPay, subNoAnswerDomain, "which payment provider handles Apple Pay tokens"),
	noAnswerQ(partDev, projectApp, subNoAnswerDomain, "how long does a watering reminder snooze last"),
	noAnswerQ(partDev, projectApp, subNoAnswerDomain, "which crash reporting service does the app use on Android"),
	noAnswerQ(partDev, projectPay, subNoAnswerShort, "latency"),
	noAnswerQ(partDev, projectApp, subNoAnswerShort, "dark mode"),
	noAnswerQ(partDev, projectPay, subNoAnswerUnrelat, "recipe for lemon cake"),
	noAnswerQ(partDev, projectApp, subNoAnswerUnrelat, "who won the football match last night"),
	noAnswerQ(partHoldout, projectPay, subNoAnswerDomain, "what is the database backup retention period for the ledger"),
	noAnswerQ(partHoldout, projectPay, subNoAnswerDomain, "what timeout does the HTTP client use for calls to the bank"),
	noAnswerQ(partHoldout, projectApp, subNoAnswerDomain, "which Android emulator image do we use for tests"),
	noAnswerQ(partHoldout, projectApp, subNoAnswerDomain, "what is the maximum photo size the server accepts"),
	noAnswerQ(partHoldout, projectPay, subNoAnswerShort, "invoices"),
	noAnswerQ(partHoldout, projectApp, subNoAnswerShort, "tablet layout"),
	noAnswerQ(partHoldout, projectPay, subNoAnswerUnrelat, "capital city of Australia"),
	noAnswerQ(partHoldout, projectApp, subNoAnswerUnrelat, "best hiking boots for winter"),

	crossQ(partDev, projectApp, "which header makes a repeated charge request safe to retry", "pay-idem"),
	crossQ(partDev, projectPay, "does the plant list work offline with SQLite caching", "app-offline"),
	crossQ(partDev, projectApp, "which tool runs the goose migration job before a deploy", "pay-migrate"),
	crossQ(partDev, projectPay, "which languages does the interface support through i18next", "app-i18n"),
	crossQ(partHoldout, projectApp, "what fraud score sends an order to manual review", "pay-fraud"),
	crossQ(partHoldout, projectPay, "which routing library with typed params do the screens use", "app-nav"),
	crossQ(partHoldout, projectApp, "which port does the local docker compose Postgres use", "pay-env"),
	crossQ(partHoldout, projectPay, "what list component replaced FlatList for scrolling performance", "app-perf"),

	multiQ(partDev, projectPay, "how do I follow one request through logs and traces", "pay-obs-logs", "pay-obs-trace"),
	multiQ(partDev, projectPay, "what do we know about how merchant API credentials are handled", "pay-sec-hash", "pay-sec-rotate", "pay-sec-scope"),
	multiQ(partDev, projectApp, "rules for tracking what users do in the app", "app-analytics", "app-privacy"),
	multiQ(partDev, projectApp, "how do we produce and sign a store build", "app-build-eas", "app-build-ver", "app-build-sign"),
	multiQ(partHoldout, projectPay, "what automated checks gate a Go pull request", "pay-ci-lint", "pay-ci-race"),
	multiQ(partHoldout, projectPay, "how do we ship a release and undo it", "pay-deploy", "pay-rollback"),
	multiQ(partHoldout, projectApp, "how is the visual theme defined in code", "app-style", "app-font"),
	multiQ(partHoldout, projectApp, "what happens to a plant photo between the shutter and the server", "app-camera", "app-exif"),

	// Second holdout part (GRAPH-417, round 2). It has no tuning use before the final run.
	paraQ(partHoldout2, projectPay, "why do we avoid fractional numbers for monetary values in storage", "pay-money"),
	paraQ(partHoldout2, projectPay, "when a call fails, how should the error be handled before it goes to the caller", "pay-errwrap"),
	paraQ(partHoldout2, projectPay, "intermittent red build for the settlement batch tests, what is the cause and the remedy", "pay-flaky"),
	paraQ(partHoldout2, projectPay, "how does the payment screening pipeline decide to block a purchase", "pay-fraud"),
	paraQ(partHoldout2, projectPay, "how do I run the database locally without clashing with the install on my machine", "pay-env"),
	paraQ(partHoldout2, projectPay, "which monies can customers pay in at launch", "pay-currency"),
	paraQ(partHoldout2, projectPay, "how long until a new merchant gets production credentials", "pay-onboard"),
	paraQ(partHoldout2, projectApp, "can one screen import another screen directly", "app-nav"),
	paraQ(partHoldout2, projectApp, "is it allowed to use the any type in the TypeScript code", "app-ts"),
	paraQ(partHoldout2, projectApp, "what pull request size and merge style does the user like", "app-pr"),
	paraQ(partHoldout2, projectApp, "why was the plant list laggy and what made it smooth again", "app-perf"),
	paraQ(partHoldout2, projectApp, "what time of day does the garden alert go off unless the user changes it", "app-watering"),
	paraQ(partHoldout2, projectApp, "what rules make the app usable with a screen reader", "app-a11y"),
	multiQ(partHoldout2, projectPay, "which pull request checks must pass for the Go backend", "pay-ci-lint", "pay-ci-race"),
	multiQ(partHoldout2, projectPay, "steps from tagging a version to reverting a bad one", "pay-deploy", "pay-rollback"),
	multiQ(partHoldout2, projectPay, "what is known about the time zone of the nightly bank run", "pay-settle-utc", "pay-settle-berlin"),
	multiQ(partHoldout2, projectPay, "how many days do we keep records of card activity", "pay-retention-new", "pay-retention-old"),
	multiQ(partHoldout2, projectApp, "where do colours and typefaces come from in the UI code", "app-style", "app-font"),
	multiQ(partHoldout2, projectApp, "how are pictures taken, stored and sent upstream, and what is removed from them", "app-camera", "app-exif"),
	noAnswerQ(partHoldout2, projectPay, subNoAnswerDomain, "what is the maximum number of webhook retries before we give up"),
	noAnswerQ(partHoldout2, projectPay, subNoAnswerDomain, "which bank holds the settlement account"),
	noAnswerQ(partHoldout2, projectApp, subNoAnswerDomain, "how many plants can a free user add"),
	noAnswerQ(partHoldout2, projectApp, subNoAnswerDomain, "which minimum Node version does the build need"),
	noAnswerQ(partHoldout2, projectPay, subNoAnswerShort, "chargebacks"),
	noAnswerQ(partHoldout2, projectApp, subNoAnswerShort, "splash screen"),
	noAnswerQ(partHoldout2, projectPay, subNoAnswerShort, "pagination"),
	noAnswerQ(partHoldout2, projectPay, subNoAnswerUnrelat, "how to change a bicycle tyre"),
	noAnswerQ(partHoldout2, projectApp, subNoAnswerUnrelat, "population of Iceland"),
	noAnswerQ(partHoldout2, projectPay, subNoAnswerUnrelat, "origin of the word salary"),
	crossQ(partHoldout2, projectApp, "what model score blocks a payment outright", "pay-fraud"),
	crossQ(partHoldout2, projectPay, "how large may a change set be before it is merged", "app-pr"),
	crossQ(partHoldout2, projectPay, "is any allowed under the strict compiler settings", "app-ts"),
	crossQ(partHoldout2, projectApp, "how are amounts of money represented in the database", "pay-money"),
})

const (
	wantMemoriesPerProject = 30
	wantLongMemories       = 8
	longMemoryMin          = 500
	longMemoryMax          = 900
)

// minPerPart is the minimum number of queries of a class in dev and the first holdout part.
var minPerPart = map[string]int{
	classParaphrase:   9,
	classSuperseded:   3,
	classContradicted: 2,
	classNoAnswer:     7,
	classCrossProject: 4,
	classMultiAnswer:  4,
}

// minPerHoldout2 is the same for the second holdout part, which has no superseded or
// contradicted queries. It holds at least 12 unanswered and 18 answered queries.
var minPerHoldout2 = map[string]int{
	classParaphrase:   12,
	classNoAnswer:     10,
	classCrossProject: 4,
	classMultiAnswer:  5,
}

// minHoldout2Unanswered and minHoldout2Answered are the size floors of the second holdout part.
const (
	minHoldout2Unanswered = 12
	minHoldout2Answered   = 18
)

var dateRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)

// supersededPairs maps the key of each newer memory to the key of the older one it replaces.
func supersededPairs() map[string]string {
	out := map[string]string{}
	for _, q := range evalSetQueries {
		if q.class == classSuperseded {
			out[q.want[0]] = q.older
		}
	}
	return out
}

func memoryIndex(t *testing.T) map[string]setMemory {
	t.Helper()
	idx := map[string]setMemory{}
	for _, m := range evalSetMemories {
		if _, dup := idx[m.key]; dup {
			t.Fatalf("duplicate memory key %q", m.key)
		}
		idx[m.key] = m
	}
	return idx
}

func TestEvalSetCorpus_Memories(t *testing.T) {
	idx := memoryIndex(t)
	perProject := map[string]int{}
	long := 0
	for _, m := range evalSetMemories {
		perProject[m.project]++
		if strings.TrimSpace(m.args.Text) == "" {
			t.Errorf("memory %q has no text", m.key)
		}
		if !strings.HasPrefix(m.key, m.project+"-") {
			t.Errorf("memory %q does not start with its project %q", m.key, m.project)
		}
		if n := len(m.args.Text); n >= longMemoryMin && n <= longMemoryMax {
			long++
		} else if n > longMemoryMax {
			t.Errorf("memory %q has %d characters, above %d", m.key, n, longMemoryMax)
		}
	}
	for _, p := range []string{projectPay, projectApp} {
		if perProject[p] != wantMemoriesPerProject {
			t.Errorf("project %s has %d memories, want %d", p, perProject[p], wantMemoriesPerProject)
		}
	}
	if long < wantLongMemories {
		t.Errorf("%d long memories, want at least %d of %d to %d characters", long, wantLongMemories, longMemoryMin, longMemoryMax)
	}
	if len(idx) != 2*wantMemoriesPerProject {
		t.Errorf("%d memories, want %d", len(idx), 2*wantMemoriesPerProject)
	}
}

// Store skips a memory that sameStatement matches, which would shift every document id.
func TestEvalSetCorpus_NoMemoryTripsTheDuplicateCheck(t *testing.T) {
	for i, a := range evalSetMemories {
		for _, b := range evalSetMemories[i+1:] {
			if a.project == b.project && sameStatement(a.args.Text, b.args.Text) {
				t.Errorf("memories %q and %q count as duplicates", a.key, b.key)
			}
		}
	}
}

func TestEvalSetCorpus_QueriesAreWellFormed(t *testing.T) {
	idx := memoryIndex(t)
	texts := map[string]bool{}
	for _, m := range evalSetMemories {
		texts[strings.ToLower(strings.TrimSpace(m.args.Text))] = true
	}
	ids, queryTexts := map[string]bool{}, map[string]bool{}
	for _, q := range evalSetQueries {
		t.Run(q.id, func(t *testing.T) {
			if q.id == "" || ids[q.id] {
				t.Errorf("query id %q is empty or repeated", q.id)
			}
			ids[q.id] = true
			if strings.TrimSpace(q.text) == "" || queryTexts[q.text] {
				t.Errorf("query text %q is empty or repeated", q.text)
			}
			queryTexts[q.text] = true
			if texts[strings.ToLower(strings.TrimSpace(q.text))] {
				t.Errorf("query text %q equals a memory text", q.text)
			}
			if q.part != partDev && q.part != partHoldout && q.part != partHoldout2 {
				t.Errorf("part %q", q.part)
			}
			if q.project != projectPay && q.project != projectApp {
				t.Errorf("project %q", q.project)
			}
			if _, ok := minPerPart[q.class]; !ok {
				t.Errorf("class %q", q.class)
			}
			checkQueryShape(t, q, idx)
		})
	}
}

func checkQueryShape(t *testing.T, q setQuery, idx map[string]setMemory) {
	t.Helper()
	for _, k := range q.want {
		m, ok := idx[k]
		if !ok {
			t.Errorf("expected key %q does not exist", k)
		} else if m.project != q.project {
			t.Errorf("expected key %q is in project %s, query is asked in %s", k, m.project, q.project)
		}
	}
	if (q.class == classNoAnswer) != (q.sub != "") {
		t.Errorf("sub %q does not fit class %q", q.sub, q.class)
	}
	switch q.class {
	case classNoAnswer:
		if len(q.want) != 0 || q.older != "" || q.source != "" {
			t.Errorf("a no-answer query must expect nothing")
		}
	case classCrossProject:
		src, ok := idx[q.source]
		if len(q.want) != 0 || !ok || src.project == q.project {
			t.Errorf("a cross-project query expects nothing and names a source in the other project (source %q)", q.source)
		}
	case classSuperseded:
		checkSuperseded(t, q, idx)
	case classContradicted:
		if len(q.want) != 2 {
			t.Errorf("a contradicted query expects both memories, got %d", len(q.want))
		}
	case classMultiAnswer:
		if len(q.want) < 2 || len(q.want) > 3 {
			t.Errorf("a multi-answer query expects 2 or 3 memories, got %d", len(q.want))
		}
	default:
		if len(q.want) != 1 {
			t.Errorf("a %s query expects 1 memory, got %d", q.class, len(q.want))
		}
	}
}

// The text of the newer memory must say that it is newer, so the answer needs no outside knowledge.
func checkSuperseded(t *testing.T, q setQuery, idx map[string]setMemory) {
	t.Helper()
	if len(q.want) != 1 {
		t.Fatalf("a superseded query expects the newer memory only, got %d", len(q.want))
	}
	newer, older := idx[q.want[0]], idx[q.older]
	if older.key == "" || older.project != newer.project {
		t.Fatalf("older memory %q is missing or in another project", q.older)
	}
	nd, od := dateRe.FindString(newer.args.Text), dateRe.FindString(older.args.Text)
	if nd == "" || od == "" || nd <= od {
		t.Errorf("newer memory is dated %q and older %q: the newer date must be later", nd, od)
	}
}

func TestEvalSetCorpus_PartsAndClasses(t *testing.T) {
	count := map[string]map[string]int{partDev: {}, partHoldout: {}, partHoldout2: {}}
	keyParts := map[string]map[string]bool{}
	keyUses := map[string]int{}
	for _, q := range evalSetQueries {
		count[q.part][q.class]++
		keys := append([]string{q.older, q.source}, q.want...)
		for _, k := range keys {
			if k == "" {
				continue
			}
			if keyParts[k] == nil {
				keyParts[k] = map[string]bool{}
			}
			keyParts[k][q.part] = true
			if q.class != classCrossProject {
				keyUses[k+"|"+q.part]++
			}
		}
	}
	for k, parts := range keyParts {
		if parts[partDev] && (parts[partHoldout] || parts[partHoldout2]) {
			t.Errorf("memory %q is a target in dev and in a holdout part", k)
		}
	}
	for part, perClass := range count {
		want := minPerPart
		if part == partHoldout2 {
			want = minPerHoldout2
		}
		for class, min := range want {
			if perClass[class] < min {
				t.Errorf("part %s has %d %s queries, want at least %d", part, perClass[class], class, min)
			}
		}
	}
	for k, n := range keyUses {
		if n > 1 {
			t.Errorf("memory %q is the target of %d non-cross queries in one part", k, n)
		}
	}
}

func TestEvalSetCorpus_Holdout2Size(t *testing.T) {
	unanswered, answered := 0, 0
	for _, q := range evalSetQueries {
		if q.part != partHoldout2 {
			continue
		}
		if len(q.want) == 0 {
			unanswered++
		} else {
			answered++
		}
	}
	if unanswered < minHoldout2Unanswered || answered < minHoldout2Answered {
		t.Errorf("holdout2 has %d unanswered and %d answered queries, want at least %d and %d", unanswered, answered, minHoldout2Unanswered, minHoldout2Answered)
	}
}

// The first holdout part is used up, so its wording must not return in holdout2.
func TestEvalSetCorpus_Holdout2WordingIsNew(t *testing.T) {
	old := map[string]bool{}
	for _, q := range evalSetQueries {
		if q.part != partHoldout2 {
			old[strings.ToLower(q.text)] = true
		}
	}
	for _, q := range evalSetQueries {
		if q.part == partHoldout2 && old[strings.ToLower(q.text)] {
			t.Errorf("holdout2 query %q repeats an older query", q.text)
		}
	}
}

func TestScoreGroup(t *testing.T) {
	tests := []struct {
		name string
		qs   []setQuery
		outs []setOutcome
		want groupScore
	}{
		{
			name: "answered query found at rank 2",
			qs:   []setQuery{{want: []string{"a"}}},
			outs: []setOutcome{{keys: []string{"x", "a"}}},
			want: groupScore{mrr: 0.5, recall: 1, n: 1, nAnswered: 1},
		},
		{
			name: "answered query missed",
			qs:   []setQuery{{want: []string{"a"}}},
			outs: []setOutcome{{keys: []string{"x"}}},
			want: groupScore{n: 1, nAnswered: 1},
		},
		{
			name: "two expected, one found",
			qs:   []setQuery{{want: []string{"a", "b"}}},
			outs: []setOutcome{{keys: []string{"b", "x"}}},
			want: groupScore{mrr: 1, recall: 0.5, n: 1, nAnswered: 1},
		},
		{
			name: "empty answer with a result is junk, without is clean",
			qs:   []setQuery{{}, {}},
			outs: []setOutcome{{keys: []string{"x"}}, {}},
			want: groupScore{junk: 0.5, n: 2, nEmpty: 2},
		},
		{
			name: "superseded: older ranks above newer",
			qs:   []setQuery{{want: []string{"new"}, older: "old"}},
			outs: []setOutcome{{keys: []string{"old", "new"}}},
			want: groupScore{mrr: 0.5, recall: 1, olderReturned: 1, olderAbove: 1, n: 1, nAnswered: 1, nSuperseded: 1},
		},
		{
			name: "superseded: newer first, older returned below",
			qs:   []setQuery{{want: []string{"new"}, older: "old"}},
			outs: []setOutcome{{keys: []string{"new", "old"}}},
			want: groupScore{mrr: 1, recall: 1, newerFirst: 1, olderReturned: 1, n: 1, nAnswered: 1, nSuperseded: 1},
		},
		{
			name: "superseded: only the older one returned counts as above",
			qs:   []setQuery{{want: []string{"new"}, older: "old"}},
			outs: []setOutcome{{keys: []string{"old"}}},
			want: groupScore{olderReturned: 1, olderAbove: 1, n: 1, nAnswered: 1, nSuperseded: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := scoreGroup(tt.qs, tt.outs); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestSummariseGap(t *testing.T) {
	pts := []gapPoint{{top: 0.40, empty: true}, {top: 0.60, empty: true}, {top: 0.50}, {top: 0.90}}
	g := summariseGap(pts, []float64{0.45, 0.55, 0.95})
	if g.maxEmpty != 0.60 || g.minAnswered != 0.50 || g.nEmpty != 2 || g.nAnswered != 2 {
		t.Fatalf("summary %+v", g)
	}
	if g.separates() {
		t.Error("the ranges overlap, so no floor separates them")
	}
	want := []gapRow{{0.45, 1, 0}, {0.55, 1, 1}, {0.95, 0, 2}}
	for i, w := range want {
		if g.rows[i] != w {
			t.Errorf("row %d: got %+v, want %+v", i, g.rows[i], w)
		}
	}
	clean := summariseGap([]gapPoint{{top: 0.3, empty: true}, {top: 0.5}}, nil)
	if !clean.separates() {
		t.Error("0.3 against 0.5 is separable")
	}
	if summariseGap([]gapPoint{{top: 0.5}}, nil).separates() {
		t.Error("a group without empty queries cannot be separated")
	}
}

func TestFloorGrid(t *testing.T) {
	g := floorGrid(denseFloorLow, denseFloorHigh, denseFloorStep)
	if len(g) != 14 || g[0] != 0.30 || g[1] != 0.35 || g[len(g)-1] != 0.95 {
		t.Errorf("grid %v", g)
	}
}

func TestEvalSetOutputLines(t *testing.T) {
	qs := []setQuery{
		{id: "q01", class: classParaphrase, project: projectPay, text: "a", want: []string{"k"}},
		{id: "q02", class: classNoAnswer, sub: subNoAnswerShort, project: projectApp, text: "b"},
	}
	outs := []setOutcome{{keys: []string{"k"}, top: 0.6, rerank: 2.5, hasRerank: true}, {keys: []string{"z"}, top: 0.4}}
	for _, l := range append(scoreLines(partDev, "dense-nofloor", qs, outs), gapLines(partDev, "dense-nofloor", "gap", qs, outs, false, []float64{0.5})...) {
		if !strings.HasPrefix(l, "EVALSET dev dense-nofloor ") {
			t.Errorf("line not in the fixed form: %q", l)
		}
	}
	rl := gapLines(partDev, "rerank", "gap-rerank", qs, outs, true, []float64{0})
	if !strings.Contains(strings.Join(rl, "\n"), "missing=1") {
		t.Errorf("a query without rerank score must count as missing: %v", rl)
	}
}

func TestSupersededPairs(t *testing.T) {
	pairs := supersededPairs()
	if len(pairs) != 6 {
		t.Fatalf("pairs = %d, want 6 (3 dev, 3 holdout)", len(pairs))
	}
	pos := map[string]int{}
	for i, m := range evalSetMemories {
		pos[m.key] = i
	}
	for newer, older := range pairs {
		if _, ok := pos[older]; !ok {
			t.Errorf("older memory %q of %q is not in the corpus", older, newer)
		}
		if pos[older] >= pos[newer] {
			t.Errorf("older memory %q must be stored before %q", older, newer)
		}
	}
}

func TestEvalReplaceEnv(t *testing.T) {
	for in, want := range map[string]bool{"": false, "0": false, "1": true} {
		if got, err := evalReplace(in); err != nil || got != want {
			t.Errorf("evalReplace(%q) = %v, %v, want %v", in, got, err, want)
		}
	}
	if _, err := evalReplace("yes"); err == nil {
		t.Error("evalReplace(yes): want an error")
	}
}

func TestEvalSharedCorpus(t *testing.T) {
	if len(evalSharedMemories) != 6 || len(evalSharedQueries) != 6 {
		t.Fatalf("memories = %d, queries = %d, want 6 and 6", len(evalSharedMemories), len(evalSharedQueries))
	}
	keys := map[string]bool{}
	for _, m := range evalSharedMemories {
		if keys[m.key] || !strings.HasPrefix(m.key, projectShared+"-") || m.project != projectShared {
			t.Errorf("memory %q: duplicate key or wrong project %q", m.key, m.project)
		}
		keys[m.key] = true
		for _, banned := range []string{"Ledgerline", "Pocketgarden", "payment", "garden"} {
			if strings.Contains(strings.ToLower(m.args.Text), strings.ToLower(banned)) {
				t.Errorf("shared memory %q is about one project (%q)", m.key, banned)
			}
		}
	}
	wanted := map[string]bool{}
	for _, q := range evalSharedQueries {
		if q.class != classShared || q.part != partDev || len(q.want) != 1 || !keys[q.want[0]] {
			t.Errorf("query %q: class %q part %q want %v", q.text, q.class, q.part, q.want)
		}
		if wanted[q.want[0]] {
			t.Errorf("memory %q answers two queries", q.want[0])
		}
		wanted[q.want[0]] = true
	}
}

func TestSharedEnv(t *testing.T) {
	for in, want := range map[string]bool{"": false, "0": false, "1": true} {
		if got, err := evalShared(in); err != nil || got != want {
			t.Errorf("evalShared(%q) = %v, %v, want %v", in, got, err, want)
		}
	}
	if _, err := evalShared("yes"); err == nil {
		t.Error("evalShared(yes): want an error")
	}
}

func TestRankStats(t *testing.T) {
	outs := []setOutcome{{keys: []string{"a", "w"}}, {keys: []string{"x", "y", "z", "q", "r", "w"}}, {keys: []string{"w"}}}
	qs := []setQuery{{want: []string{"w"}}, {want: []string{"w"}}, {want: []string{"w"}}}
	recall, mrr := rankStats(qs, outs, 5)
	if recall != 2.0/3 || mrr != (0.5+0+1)/3 {
		t.Errorf("recall = %v, mrr = %v", recall, mrr)
	}
}
