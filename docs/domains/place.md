# Place

One history per person and title, and what "played", "continue" and "next episode" mean.

## Words

- **Place:** where a person stopped in a title.
- **Played:** the person has watched it.
- **Continue watching:** titles stopped part-way and each show's next episode, specials aside.
- **Next episode:** the regular episode after the one a person last watched to its end, in the show's order.

## Must not

Know devices, playbacks or HTTP. Show one person another's history.

## Rules

1. One history per profile and title, whichever device or version was watched. Only Place writes it, and deletes it only with its person, when the operator purges them (People 17).
2. An older or late report never undoes a newer one.
   - 2a. A place's time is the database's, read after the write holds its playback's row (`clock_timestamp()`, never `now()` or an app's clock), so the report the database took last that moved the place wins. A report that doesn't move its playback's position doesn't write the place. A report after its playback ended carries the time that playback last moved the place.
3. Taking a title off Continue watching keeps its place; it returns when watched again.
4. Continue watching is the same on every device.
5. A special is never a show's next episode and never moves it; one stopped part-way is listed on its own.
6. Marking watched clears a title's stopped-at position; marking unwatched clears both watched and position. A season or show means its regular episodes, not specials (an individual special may still be marked directly). A watched mark changes a show's Continue watching entry only when it covers the named episode, advancing it to the first later unwatched regular episode (or removing it if none); unmarking the last finished episode that a next-episode entry follows moves it back to that episode unstarted. Marking or unmarking never adds a title to Continue watching, unmarking a part-way title removes it, and playing keeps deriving the next episode as before. A report from an ended playback at or before a mark changes neither position nor watched state, while a still-open playback moving after a mark updates position (a watched mark keeps watched until explicitly marked unwatched).
