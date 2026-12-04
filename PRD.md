# PRD: what we deliver next

[PRODUCT.md](PRODUCT.md) says in full what jellyscale is. This page says what we deliver next, in what order, and how we know it's done. The product manager keeps it current. Each task's `priority` and the board's Priority field hold the priorities: https://github.com/orgs/jellyscale-org/projects/2

## The product

jellyscale is a self-hosted streaming server for one private collection of films and shows. It runs on several machines and keeps playing when one is lost. Octave's apps are its client. The goal (D-20261204-north-star): **a working server that grows by adding machines, used by a real Octave app.**

## Who it's for

Operators who run it for a household, friends and family, or a community. Viewers, who only ever see Octave. See PRODUCT.md, "Who it's for".

## What we deliver, in order

A milestone is done when its "done when" sentence has been shown. Octave builds its side at the same time, and each milestone names the Octave work it waits on.

**M1. A real app plays a film.** Done when an Octave developer starts jellyscale from main on their own machine with the test films, opens their own build of Octave Web at that server's address in Chromium, signs in and presses Play on a film. A film the browser can play is sent as it is, and the time to the first picture is stated.
- Tasks: JS-308 (the first of Play's four parts; then JS-370, JS-380, JS-371), JS-383. Done: JS-307 and, with it, JS-369: Octave can run a server and sign in from its own web build.
- Octave: lists and title pages on the contract (octave#546, #548), and its web player on Play.

**M2. Octave works on a TV and remembers your place.** Done when a TV running Octave is approved from Octave Web on a phone, lists Films with posters and plays a film as it is. A film stopped on the TV then carries on in the browser at the same place, and shows in Continue watching.
- Tasks: JS-382, JS-311, JS-373, JS-370, JS-309, JS-365, JS-366, JS-367, JS-377.
- Octave: TV sign-in (octave#398), the TV player (octave#554) and the approval screen.

**M3. First proof that it scales.** Done when, with two copies of every part running, stopping any one machine while films play as they are costs viewers at most a moment of buffering. Tasks: JS-375, and JS-380 (films already playing go on through a database outage).

**M4. Any film plays.** Done when a Dolby Vision or HDR rip, a DVD rip with image subtitles and an AV1 release each play on a TV, a phone and a browser, in the languages the viewer chose.
- Tasks: JS-371, JS-342, JS-381, JS-312 to JS-316, JS-345.
- Octave: playing converted streams and subtitles.

**M5. Stage 1 done: the test installation moves over.** Done when its people sign in to the new server, find their history, and you approve the switch.
- Tasks: JS-334, JS-317, JS-318, JS-336, JS-368, JS-319, JS-361, JS-374.
- Octave: the first admin screen, and an Octave Web release to ship.

Then, as already decided (D-20261128-outside-metadata), titles' information from the files beside them (JS-330, JS-331, JS-337). Then **M6. Proven to scale for converted films:** JS-320, JS-376, JS-354, JS-321. The rest of PRODUCT.md's road follows, in its order.

## What "horizontally scalable" means, as tests

1. **Every part runs as several copies that share only the database and the stores.** Proven for the API by the Go tests only: copies start together and agree, and signing out takes effect on every copy. Workers run no playback yet, so they are unproven.
2. **Losing any one machine mid-film costs at most a moment of buffering.** Films played as they are at M3 (JS-375); converted films and a database switchover at M6 (JS-320, JS-321). Films already playing through a database outage: JS-380 (M3).
3. **More machines, more viewers, shown as counts.** With a given number of workers, the server takes the conversions it says it has room for and tells the next viewer plainly that it is busy. One more worker, with no restart, lets more start (JS-376, M6).
4. **The cluster grows and shrinks by itself on Kubernetes.** Stage 6 (JS-328).

## Are we on time?

No date has been set, so we can't be late yet. The facts:
- The product was reset on 27 November. The new server's first change merged on 28 November.
- 16 tasks (132 criteria) merged in seven days. None has been used by a real app or device. No film plays yet.
- The biggest task took longest: JS-304, with 18 criteria, ran from 30 November to 2 December. Every task is now at most five criteria.
- How long a task takes to build hasn't been logged since the reset. Unmeasured.

**A floor, not a forecast:** at about one small task a day per builder, as on 3 and 4 December, M1 is one task away (JS-308), and M2 about seven per builder. Play is the first work with real players, and the video engine isn't wired for it yet. The real pace is unmeasured until JS-308 lands.

**How we judge it:** you set a date for each milestone, or decide there is none. Each week the product manager reports, for each milestone, the tasks done and left and the date its "done when" was shown. A milestone is on time if it is shown by its date.

## Priority

- **P0:** M1 and M2, the working Octave app.
- **P1:** M3 and M4.
- **P2:** M5, M6 and the rest of the road, in order.
- **P3:** parked. Helps no milestone yet.

A builder takes lower-priority work only when no higher-priority task is buildable in its lane.

## What is a distraction

**The test:** does the work bring the next "done when" closer, or is a task on the way waiting for it? If neither, it waits.

Two things always go ahead:
- a check failing the merge queue on a correct build right now;
- a broken "never" rule: a credential or personal data where it mustn't be, data lost, access without permission, or a failure left silent.

A problem found during a task goes to the product manager, not into hours of rework (D-20261204-north-star). Anything built because another server has it is always a distraction.

**Parked now:** the video engine's test isolation and CI tuning (JS-341, JS-348 to JS-353), more detail in logs (JS-360), tidying documents (JS-357), a flashing check for trailers (#370), review scores (#320), and AI help choosing what to watch.

## Risks

- **Nothing has met a real player yet.** M1 may force changes to the contract Octave builds against.
- **Play isn't wired to the video engine,** which still has the earlier server's shapes (docs/engine/gaps.md). How long JS-308 takes is unmeasured.
- **The process is heavy for the size of the tasks:** design, review, CI in six slices, and merge-queue failures from flaky engine checks (two in the last ten merges). Its cost per task isn't measured.
- **Reviews still miss defects.** An outside review found defects in JS-304 and JS-305 after their reviews had passed. Landing what mostly works is faster, but follow-ups need priorities, not a pile.
- **Octave has its own plan.** Every milestone also waits on Octave.
- **Apple's own player is unproven** (#331, JS-333). It could force a contract change later.
