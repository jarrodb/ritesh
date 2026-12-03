---
"riteshjs": minor
---

`persist` on `createRite`: the user's home survives reloads. What they write, make, or remove in `/home/<user>` is saved to IndexedDB, one home per key, and laid over the host's files at the next start: untouched host files follow the site, edits and removals stay. `Rite.saved()` resolves once every change is stored. `store` swaps IndexedDB for the host's own.
