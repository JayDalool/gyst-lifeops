// Package secretary is the Secretary's read-only tool catalogue (Issue #236,
// CF-4). It decides what the Secretary may read, how much of it, and how fresh;
// it never decides what to say, and it calls no AI provider.
//
// # Rules
//
//   - Read-only, except propose_task and propose_project (GYST-269), which only
//     hand input to a Proposer; nothing exists until Jay taps Confirm (see
//     internal/approvals). They are offered only when Deps.Proposer is set.
//     Every other tool reads stored rows. The one side effect is a Hevy
//     refresh through services.SyncTraining, started by EnsureFresh.
//   - Explicit allowlist. A tool exists only if its name is in the allowlist in
//     catalogue.go; New rejects any other name, a duplicate, an empty
//     description, a nil Run and an unknown freshness source.
//   - No AI call, no route, no environment. This package imports services,
//     models, clock, healthcoach (only the Tool type) and the standard library.
//     It does not import handlers, net/http, os or os/exec (noprovider_test.go
//     checks this).
//   - Time comes from the application clock (Service.Clock), never time.Now.
//   - Errors the model can see are fixed strings that never repeat the input.
//   - Free text written by someone else (an event title, a mail subject, a
//     name) leaves this package inside an Envelope after Clean. Task, project,
//     course and workout titles are Jay's own and are cleaned and capped.
//   - Keys in a tool result are fixed snake_case words written in code, never
//     data (no name, title, date or any text from Jay, a provider or another
//     person). A reader that groups by data returns a list of objects such as
//     {"group": name}. cleanNames cleans values only and relies on this; a
//     reader that must key by data first adds key cleaning with a fixed
//     collision rule (GYST-170).
//   - Logs hold the source, the outcome and the duration. Never a title, a name
//     or a tool result.
//   - The guard withholds keys, codes and ID numbers it recognises (see "The
//     guard"). It is a filter with stated limits, not a guarantee: read them
//     there before relying on it.
//
// # GET versus POST (Issue #188)
//
// BuildDayBrief is pure: it reads stored rows and the freshness state with
// Peek, and never syncs or writes, so a GET may call it. Catalogue.Tools is for
// POST paths only: each tool it returns first runs EnsureFresh for its Sources,
// which can start a sync. Build one Catalogue per turn: a source is checked at
// most once per Catalogue, and the Catalogue has one wait budget for all of the
// turn's tools together (Deps.Budget, WebBudget by default), counted as time
// actually spent blocked, not the model's time between tool calls.
//
// # The guard (Issue #242)
//
// Guard (guard.go) finds keys, codes and ID numbers: licence_key, api_token,
// private_key, password, otp, recovery_code, card_number, bank, sin,
// drivers_licence (secretary-brain 8.1) and, only next to a keyword, passport
// and health_card (19A S16). A hit withholds the whole item; nothing is ever
// partly masked. gate.go says what a hit does.
//
// Unit rule: the guard never checks two pieces of data as one text. The units
// are the owner's typed question, each History message, each row of each tool
// result, each row of the day brief, and the rules text. A row is one JSON
// object's own scalar fields; each scalar in an array is a row; walkRows goes
// down into every object and array. Free text is checked raw, before Clean caps
// it, because a cap can cut a key in two.
//
//   - A list tool (list_tasks, list_projects, get_courses, the Health tools,
//     the brief's task titles and last workout) leaves out a hitting item and
//     adds hidden_sensitive: n, only when n is above 0.
//   - Catalogue.Tools wraps every tool. A hit it still finds drops the result
//     and, if the context came from WithGate, cancels it with ErrWithheld, so
//     the provider's tool loop sends no further request. Without WithGate the
//     result is still dropped (fail closed) but the turn is not cancelled: only
//     a context from WithGate can stop it. The provider loops reuse the
//     context for the next request, so a cancelled one cannot send it. No
//     Secretary turn calls a provider yet; the turn code (GYST-256) owns the
//     WithGate call, the order below, storage and the spend reservation.
//   - A tool error the guard does not know to be a fixed sentence (or a panic)
//     is replaced by ErrToolFailed and stops the turn, because both provider
//     loops copy err.Error() into the next request.
//   - Each string is checked on its own, as the original text, and again inside
//     its encoded row; every key is read. Invalid UTF-8, malformed or trailing
//     JSON and a repeated key are hits, because decoding would repair or drop
//     them before the guard could see them.
//   - Call order for the turn code (GYST-256): CheckText(question), then
//     CheckRequest(rules, now, history), both before the chat row is
//     stored, before any log of the text and before the spend reservation
//     (GYST-199). A refused question is never stored and nothing is written or
//     logged for it. The turn passes only the app clock as its own part; the day brief is read
//     through get_day_brief (GYST-337).
//     When Cause(ctx) is ErrWithheld the turn answers with its sentence.
//   - Text over 1 MB, or not valid UTF-8, counts as a hit.
//   - Logs are counts only: secretary.guard.skip with count=1 for each withheld
//     row or left-out message, and secretary.guard.daily with the app day's
//     total. Never an id, a kind, the text or a hash.
//
// What the fold does not catch (no NFKC, no new dependency): homoglyphs from
// other scripts, spaced-out or dotted digits, digits written in words,
// leetspeak, base64 or other encodings, and text split across two items. The
// entropy rule does not catch hex-only secrets (they are exempt, so ids and
// hashes pass) or secrets under 32 characters, and it takes out URLs, email
// addresses and Message-IDs first, so an opaque token inside a query string,
// an address or a Message-ID passes. Independent fields, rows or turns are not
// put back together: a key split across two items is not found. The calendar tickets (#237,
// #240) must Guard each event title, description and guest name raw, before
// Clean shortens it, and as its own row.
//
// # The brief and project privacy
//
// list_projects carries each project's effective privacy (public, private or
// local_only, S15 round 7). The day brief holds no project-derived item yet:
// tasks have no project or privacy column. When a later chunk adds project items
// to the brief, each must carry its privacy the same way.
//
// # Adding a tool (calendar and mail chunks)
//
//  1. Write a builder, func(*Catalogue) []ToolSpec, and add it to builders in
//     catalogue.go. A spec that reads a synced source lists it in Sources; its
//     Run returns a value (encoded as compact JSON) or a fixed-string error. A
//     tool that takes input sets Validate, which runs before the freshness
//     check so bad input starts no sync and writes nothing. Validate is
//     required for a spec with Sources: register refuses one without it.
//  2. Add the tool's name to allowlist, in offer order, and to the literal in
//     TestRegistryEqualsAllowlist. This is the reviewed step.
//     (The calendar is wired this way: StoredCalendar reads the stored copy of the
//     primary Google calendar and a Syncer with no Sync fills the freshness slot;
//     the reading itself is the calendar.sync job, never a turn.)
//     The brief's mail slot is count only (GYST-308): Deps.Mail is a MailSource
//     whose Unread gives a number and a time, the brief shows it as mail.unread,
//     and no mail text reaches the brief. Mail text exists in exactly one place,
//     list_mail (GYST-323, ADR 0017 section 9, ADR 0009): sender, subject,
//     received time and read state as untrusted Envelopes, offered only when
//     Deps.MailList is set, which the handler does only for a mail question while
//     the Settings mail switch is On.
//  3. Pass the data source in Deps (for example Deps.Calendar, a
//     CalendarReader, whose Events returns the events and the synced-at of the
//     copy they came from in one read, so the brief's as_of describes the rows
//     it shows) and, for a source that syncs, a Syncer in Deps.Syncers
//     under "calendar" or "mail". Sync must bound itself (its own timeout and
//     lock) and must not rely on the caller's context: it keeps running after
//     the time budget, so a timeout never becomes a false failure.
//  4. Test it with secretarytest: a migrated database, a pinned clock, fictional
//     rows, FakeHealth, FakeCalendar, SlowHevy and Run. The Example shows the
//     wiring; TestBuilderHook proves the steps above.
//
// Untrusted text must go through Wrap (source "email" or "calendar") with the
// exported caps TitleCap, SubjectCap, NameCap or DescriptionCap.
package secretary
