# Playback

One viewing from Play to stop: the decision, the plan, the link, steps, track switches, refusals, limits and moves.

## Words

- **Playback:** one viewing on one device, from Play to stop.
- **Plan:** the stored decision: how the title plays (as it is, converted, re-encoded), why, and what is offered (picture steps, audio, subtitles). A viewer is shown it as "how this plays and why".
- **Step:** a lighter quality below the original.
- **Media link:** what a player fetches a playback through.
- **Reason:** plain words for a refusal or a conversion, from one list.

## Must not

Run media tools; write history rules.

## Rules

1. The server owns each playback. It is stored, any replica serves any request of it, and nothing about it lives only in one process's memory.
2. A media link opens one playback, carries no account credential, and stops working when its playback ends.
3. A playback lives while its app reports. Silent for long enough, it has ended, and an ended playback never revives. Play then starts again at the viewer's place, with their picks, without an error.
4. Refusal happens at Play, with a reason and what the viewer can do. A playback that has begun is not refused for something Play could have known. A playback that ends mid-film tells its app why in its next report. Each refused Play and each such end writes one operator log line with the title, version, reason, cause and the change the operator can make, and no viewer, device or link; the line's time is the event's.
5. A device-capability answer may be given before Play for each version from the device statement the app declares, using only that statement and the version's own ready-copy facts, never capacity, machines, jobs, history, stores or providers, and creating no playback, reservation, job, store read or provider request. A cannot-play answer uses the published `device-cannot-play` reason and its action; a playable answer is not a promise, and Play decides again and remains authoritative. An omitted answer is unknown and never means playable or cannot-play.
6. A plan offers only what the server can deliver now. Every track is listed as itself; one that can't be delivered carries its reason, and a pick is never played as another track. A Play with a track pick is refused rather than falling back to a version without that track. The answer identifies the pick and whether the app selects it in-file, receives the selected audio muxed in HLS, or renders a separate text subtitle. A soft language hint is not a pick: each kind is honored only where a declared, playable track of a version that plays as it is matches it, and otherwise changes nothing and refuses nothing. It never starts a picture conversion; a subtitle hint may be delivered through the answer's WebVTT link as an explicit pick is, only while a worker can deliver it. Hints are ignored under a data cap, on a converted picture and for a kind with an explicit pick. Commentary and audio description tracks are never hinted by published flag or title; every matching subtitle is ranked by exact language before base language, then full before forced or hearing-impaired, then first declared, and only then is in-file or WebVTT delivery decided, so an exact forced track beats a base-language full one and an exact-language WebVTT track beats a base-language in-file one. The answer's selected ids say what plays. A profile's kept track choice is not a pick either: Play never applies it automatically, an explicit per-Play pick still wins, and a kept choice that cannot play for the chosen version causes no substitution and stays kept.
7. What a playback may fetch is decided by its stored plan, never by what a link or a request says.
8. The picture is sent as it is when the device plays it. Otherwise only what the device can't handle is converted, and the picture is re-encoded last. With no track pick, a default sound the device cannot play as-is is replaced by a same-language in-file track the device plays as-is, that the engine can copy, and that has at least the channels conversion would deliver, copied rather than encoded; commentary and audio description, by flag or title, are never chosen silently, and no language changes without a pick. An explicit pick always wins. A playback whose sound is encoded anyway, as under a data cap, keeps the default. A subtitle is drawn into the picture only for a player that can show none of it. The one exception is a viewer's data cap at Play: it is always a re-encode, to the largest box the device takes whose ceiling with its sound and a quarter's headroom fits the cap, or refused `data-cap-not-met`, because a cap needs a rate ceiling and only a re-encode has one. A known limit: a capped playback is re-encoded, with stereo sound, even when the file is already under the cap. A cap is for one Play; the server keeps none, so the app sends it again with every Play, a change of version or track included.
9. Changing audio or subtitles never restarts or re-makes the picture.
10. Limits (hours, streams at once, the upload share) are enforced here, at Play and while playing, with a reason. A refusal for streams names the devices playing.
11. What the server tells a running playback can be replayed after a reconnect. A lost wakeup only delays.
12. During an upgrade, no replica serves a plan it doesn't understand.
13. Playback reports positions to Place and asks Making for work. It keeps no history and runs no tool.
14. A media link is checked against Postgres on every request, and a running send at least every five seconds; a link that can't be checked is `unavailable` and a running send is cut. A playback is live while it has no end and its last report is newer than the silence limit; one condition decides that everywhere, and a report never revives a playback.
15. A playback's record is deleted seven days after it ended or fell silent, and the trace of a refused Play or failed end with it. Each api replica deletes such records hourly. A stream replica keeps no answer about a link: only which links it has accepted, so that lookups of unknown links never hold them up.
16. A player known to misread a file's timing is sent that file repackaged, with its picture as it is, never sent it out of step; one that takes no stream is refused it as `device-cannot-play`. Contract tells Playback what the player does, from the request, and Playback never reads HTTP. Firefox reads an MP4's or QuickTime file's empty edit in the track's timescale (Mozilla bug 2071559), so plays out of step such a file whose clock starts late or whose picture starts after its sound (D-20261205-firefox-offset-sync, D-20261205-firefox-picture-starts-late).
17. A playback keeps the profile it started under. While its device's selected profile differs from that profile, its position reports write no place or watched state for either profile and the playback keeps running unchanged; reports once the original profile is selected back move its place again.
