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

## What is in the tree

The video engine ([engine/README.md](engine/README.md)), its tests and the scripts that run them. Of the earlier server only what the engine's tests read is left: some recorded observations in `compat/`. Some behaviour was proven only through the earlier server; [engine/gaps.md](engine/gaps.md) lists it with the task that has to prove it again. No server image is built or published.

## What runs on a change

A code change runs the video engine's tests against real Postgres, both kinds of S3 storage and real ffmpeg: `lint-and-unit` and `integration` ([testing.md](testing.md)). The earlier server's gates (routes, sign-in, web client, roles) are retired.
