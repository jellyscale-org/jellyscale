# People

Who someone is, and what they may see and when.

## Words

- **Account:** who signs in.
- **Profile:** a person, the holder of a history, languages and limits. Every account has at least one.
- **Device:** one signed-in app on one device.
- **Invitation:** how a new person joins, with exactly what the operator chose for them.
- **Circle:** household, friends or community.
- **Limits:** the hours a profile may watch, and the streams an account may play at once. Playback enforces them.
- **Mark:** a named fact about a title that access can read, such as `kids`. It is about the title, never about where its file is.

## Must not

Query titles. Put a credential in a link, or where page scripts can read it. Let access be decided anywhere but here.

## Rules

1. Access is decided in one place and read with every request, so a change acts at once on every replica.
2. Access reads facts about a title: its marks, its rating and its identity. Nothing that decides access names a place films are kept or a directory, so moving a file changes nobody's access.
3. No stored value signs anyone in: what the server keeps of a credential can't be used as one.
4. A credential belongs to one device. Ending it (sign-out, an account turned off or removed, a changed password) ends what that device is streaming within seconds, on every replica, while the database answers; while it does not, a film already playing may go on for up to ten minutes, nothing new starts and a known sign-out stays refused (D-20261129-sign-out-during-database-outage).
5. A failed sign-in reveals nothing about which accounts exist, and guessing is bounded without locking the real person out.
6. A native app sends its credential in a header. Octave Web's sign-in is a cookie page scripts cannot read. Neither is accepted in a link.
7. A second device, such as a TV, is approved from a device already signed in, by a code both show. A code is short-lived, bounded in number, and approves only for the person who is signed in. An approved TV signs in on the approving device's currently selected profile of the same account. A phone app approves as it is; a browser only with a fresh proof from the provider. A TV never approves another device.
8. Strong sign-in (passkeys, second factors) is the identity provider's. jellyscale adds none of its own.
9. Hiding tracks is per profile and removes nothing: a hidden track still plays when named, and a film is never left without sound.
10. One person's limits and history never show in a group.
11. A fresh proof is made at the provider for one TV code, and is used once, by that person, in that browser, within 5 minutes of the provider's return to the server. A web sign-in started from a TV's code may carry that code's proof. A proof never approves without the person's own Approve.
12. A profile's language preferences and kept audio and subtitle track choices for a title are read and written only by a device signed in as that profile: no other viewer and no operator command reaches them. The server keeps the facts; it never turns a kept choice into an automatic Play pick, substitutes another track when it cannot play for the chosen version, or erases it for being unplayable, and an explicit per-Play pick still wins. A profile keeps choices for at most 1,000 titles; keeping a newer one past that removes the least recently kept.
13. A signed-in device lists only its credential account's profiles, by opaque id and the profile's own display label, and selects one freely for that device without a fresh sign-in. A fresh native or web sign-in starts on the account's first profile; a TV signed in by approval starts on the approving device's currently selected profile of the same account, then lists and selects independently of it. Every selection is checked against the credential account, an unknown or other account's profile is refused alike, and every replica resolves the selection from shared storage. A profile's display label is a snapshot initialized from the provider account's name at a new sign-in or from the account's name by migration; it may be empty or provider-supplied, and is sanitized and bounded when read; a rename (14) replaces it.
14. Any signed-in device of an account may add a person to it and rename any of its people: no operator path and no role. A name is cleaned and bounded like every account text, is refused when nothing is left of it, and is unique within the account ignoring letter case, so a person may change only the capitals of their own name. An account holds at most `people.profileLimit` people (10 unless the operator sets another), the first included; the limit stops additions, never renames. An addition or a rename decides while holding the account, so devices racing on any replica cannot pass the limit or take one name twice, and a device whose sign-in has ended is refused. A new person starts with no preferences, picks, places or history, and adding one changes no device's profile: choosing it is a selection. A rename of a profile that is unknown, malformed or another account's is refused alike.
15. An account's display name is the account's, not a profile's: the ID-token claim the operator names (`identity.nameClaim`, `name` unless set, and never `email`), cleaned and cut at 128 characters like every account text, and replaced at each sign-in so a change shows from the next and a claim that has gone leaves none. It is read by a device signed in as that account and by nothing a request names, so no device reads another account's. It is left out of the answer, never sent empty, when none is left, and it renames no profile. It carries no history, preference or place, and no email address or picture is published with it.
