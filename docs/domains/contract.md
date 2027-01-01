# Contract (the edge)

HTTP, the published contract between jellyscale and Octave, and the one writer of refusals.

## Words

- **Capability:** a group of operations the contract declares.
- **Reason:** plain words for a refusal or a conversion, from one list. jellyscale owns what each means; Octave owns the words a viewer reads.
- **Action:** what an app may do next, such as starting again.

## Must not

Hold domain logic or SQL.

## Rules

1. The contract is the source of truth for what the server offers. An operation, an answer or a refusal is in the contract, with an example, before the server serves it.
2. Every refusal carries a reason from the one list, and each reason has one owning domain. A refusal is answered as a refusal, never inside a success.
3. Every operation declares who may call it. Nothing is open unless the contract says so and says why. Posters, backdrops, photos of people and chapter pictures may be open; any other picture taken from a film or out of its file reaches only a signed-in app, through a short-lived link.
4. Additions are compatible: an app ignores fields, reasons and actions it doesn't know. Until Octave's first public release (a jellyscale release does not end this window), a breaking change, or removing a legacy API, is allowed once the Octave Product Manager and the Octave Engineering Lead agree to it, change by change. People invited to a beta count as test clients, and a change that would break their beta waits until their app has updated. From that release on, a breaking change is a new version, served beside the old.
5. Names and shapes are jellyscale's own, chosen for Octave. None is kept because another server used it.
6. A media link carries its own permission and works with only what it carries. Its handler reads no credential, cookie or page key and runs no sign-in code, and no log carries a request's `Cookie` or `Authorization`. Octave Web fetches media with `credentials: "omit"`. A check sends a cookie with a media link and gets the same answer as without.
7. The server serves only `/api`. A page of Octave Web is named only as `publicAddress` plus a path agreed with Octave (`/tv` for approving a TV). An address the server gives out, such as a TV's `approveAt`, is built from `publicAddress`, never from the request's host.
8. App values are `<platform>-<form>`: `android-mobile`, `android-tv`, `apple-mobile`, `web`.
9. Text length limits (`minLength`, `maxLength`) count Unicode code points, not UTF-16 code units or UTF-8 bytes. Limits counted in bytes say bytes.
