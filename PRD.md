# PRD: what we deliver next

[PRODUCT.md](PRODUCT.md) says in full what jellyscale is. This page says what we deliver next, in what order, and how we know it's done. The product manager keeps it current. Each task's `priority` and the board's Priority field hold the priorities: https://github.com/orgs/jellyscale-org/projects/2

## The product

jellyscale is a self-hosted streaming server for one private collection of films and shows. It runs on several machines and keeps playing when one is lost. Octave's apps are its client. The goal (D-20261204-north-star): **a working server that grows by adding machines, used by a real Octave app.**

## Who it's for

Deployers, who install and upgrade it on their Kubernetes cluster. Operators, who run it for a household, friends and family, or a community; in a household they are often the same person. Viewers, who only ever see Octave. See PRODUCT.md, "Who it's for".

## What we deliver, in order

A milestone is done when its "done when" sentence has been shown. Octave builds its side at the same time, and each milestone names the Octave work it waits on.

**M1. A real app plays a film.** Done (2026-12-04). Octave Web's own release build signed in and played films and an episode as they are from the developer server in Chromium, with pause, seek and reports (octave#583). Time to the first picture: 36–181 ms in jellyscale's own Chromium proofs; not measured in Octave's build.
- Done: JS-307, JS-369, JS-308, JS-383; Octave's lists, title pages and web player (octave#546, #548, #583). Play's other parts moved on: JS-370 to M2, JS-380 to M3, JS-371 to M4.

**M2. Octave works on a TV and remembers your place.** Done when a TV running Octave is approved from Octave Web on a phone, lists Films with posters and plays a film as it is. A film stopped on the TV then carries on in the browser at the same place, and shows in Continue watching.
- Tasks: JS-382, JS-387, JS-311, JS-373, JS-370, JS-309, JS-390, JS-365, JS-366, JS-367, JS-377, JS-394. After M2: JS-393.
- The TV approval proof is the done-when demonstration with Octave's real TV and web builds (octave#398, #411), not a stand-in.
- Octave: TV sign-in (octave#398), the TV player (octave#554), how pictures are reached (octave#399) and the approval screen.

**M3. First proof that it scales.** Done when, with two copies of every part running, stopping any one machine while films play as they are costs viewers at most a moment of buffering. Tasks: JS-375, and JS-380 (films already playing go on through a database outage).

**M4. Any film plays.** Done when a Dolby Vision or HDR rip, a DVD rip with image subtitles and an AV1 release each play on a TV, a phone and a browser, in the languages the viewer chose.
- Tasks: JS-371, JS-342, JS-381, JS-385, JS-312 to JS-316, JS-345.
- Octave: playing converted streams and subtitles.

Beside M3 and M4: JS-398, a deployer installs from plain manifests or a Helm chart (P1).

**M5. Stage 1 done on the owner's cluster.** Done when the test installation's people, signed in afresh through the identity provider, watch on their own phones, TVs and browsers using an Octave Web release this server ships; the owner's installation runs from the published manifests or chart; the operator sets viewers' default languages from the admin area; the owner has signed in to Octave's Android phone app with a passkey on a real phone; and you approve stage 1 as done. Nothing carries over from the earlier server.
- Tasks: JS-334, JS-317, JS-318, JS-336, JS-368, JS-361, JS-374, JS-398.
- Octave: the first admin screen, and an Octave Web release to ship.

**M6. Documented.** Done when someone new to jellyscale installs it on a fresh cluster from the documentation site alone, signs in through every provider it calls tested, approves a TV and plays a film; its pictures show the Octave release this server ships; and the owner approves its look. Tasks: JS-399, JS-400, JS-401. JS-400 may start after M2.

Then, as already decided (D-20261128-outside-metadata), titles' information from the files beside them (JS-330, JS-331, JS-337). Then **M7. Proven to scale for converted films:** JS-320, JS-376, JS-354, JS-321. The rest of PRODUCT.md's road follows, in its order.

## What "horizontally scalable" means, as tests

1. **Every part runs as several copies that share only the database and the stores.** Proven for the API by the Go tests only: copies start together and agree, and signing out takes effect on every copy. Workers run no playback yet, so they are unproven.
2. **Losing any one machine mid-film costs at most a moment of buffering.** Films played as they are at M3 (JS-375); converted films and a database switchover at M7 (JS-320, JS-321). Films already playing through a database outage: JS-380 (M3).
3. **More machines, more viewers, shown as counts.** With a given number of workers, the server takes the conversions it says it has room for and tells the next viewer plainly that it is busy. One more worker, with no restart, lets more start (JS-376, M7).
4. **The cluster grows and shrinks by itself on Kubernetes.** Stage 6 (JS-328).

## Progress

There are no due dates. A milestone is done when its "done when" has been shown; until then the product manager keeps what is done and left for it.

## Priority

- **P0:** M2, the working Octave app.
- **P1:** M3 and M4, and JS-398.
- **P2:** M5, M6, M7 and the rest of the road, in order.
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

- **Only Chromium has met a real player.** Android, Firefox and an HTTPS front are unproven (JS-387), and Octave's TV player may still force changes to the contract.
- **Converting isn't wired to the video engine** (docs/engine/gaps.md). Only films a device plays as they are can be watched, and how long the first conversion task takes is unmeasured.
- **The process is heavy for the size of the tasks:** design, review, CI in six slices, and merge-queue failures from flaky engine checks (two in the last ten merges). Its cost per task isn't measured.
- **Reviews still miss defects.** An outside review found defects in JS-304 and JS-305 after their reviews had passed. Landing what mostly works is faster, but follow-ups need priorities, not a pile.
- **Octave has its own plan.** Every milestone also waits on Octave.
- **Apple's own player is unproven** (#331, JS-333). It could force a contract change later.
