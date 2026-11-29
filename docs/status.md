# Status

jellyscale is being rebuilt: a new plan and new server code, with only the video engine brought over (D-20261128-start-net-new).

| | State |
|---|---|
| The new server | Nothing built. The plan is in `tasks/`, in `tasks/order.txt` order |
| The video engine | In the tree, with its tests. It still carries some of the earlier server's shapes, and no program runs it ([engine/gaps.md](engine/gaps.md)) |
| The earlier server | Removed from the tree (D-20261128-remove-old-server). The tag `pre-rebuild` keeps it, with its documents, and builds it. `main` builds no server that can be run |
| Octave | Asked to pause building against the earlier contract until a new one is published |
| The owner's test installation | Runs the `pre-rebuild` build until the new server can replace it |

## What is built

Nothing of the new server. This section lists each capability as it lands, in the words of PRODUCT.md.

- **Sign in and watch — the API and the `api` start (JS-301):** an app can learn that jellyscale runs at an address, which versions it serves and what each version offers, without signing in; a developer can read the published contract from the running server. An operator starts the `api` role with one configuration file, and replicas agree on a database before any of them answers. No viewer data is served yet.
- **Sign in and watch — where films are kept:** an operator declares each place films are kept, and the place for what the server makes, on a local disk or in object storage, each with its own credentials from the environment, and `jellyscale location check` says before rollout what would be refused and which places answer. No role reads or writes a place yet.

### People

- **Sign in on a phone (JS-305):** the API for a phone app to sign a person in on the operator's identity provider and stay signed in, sign-out, operators chosen by the provider, removals at the provider noticed within an hour, and the operator's account commands ([operating/sign-in.md](operating/sign-in.md)). Exercised against PocketID 2.19.3 by the integration tests, once with a passkey from Chromium's virtual authenticator, and once from an Android emulator's browser with a login code; not by Octave's apps, which don't use it yet, and with no passkey on a real phone. The address a phone app is returned to (`cloud.jellyscale.octave:/sign-in`) is provisional until Octave names its scheme.

## What is in the tree

The video engine ([engine/README.md](engine/README.md)), its tests and the scripts that run them. Of the earlier server only what the engine's tests read is left: some recorded observations in `compat/`. Some behaviour was proven only through the earlier server; [engine/gaps.md](engine/gaps.md) lists it with the task that has to prove it again. No server image is built or published.

## What runs on a change

A code change runs the video engine's tests against real Postgres, both kinds of S3 storage and real ffmpeg: `lint-and-unit` and `integration` ([testing.md](testing.md)). The earlier server's gates (routes, sign-in, web client, roles) are retired.
