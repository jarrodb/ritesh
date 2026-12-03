import type { EggDef } from "../contracts.js"
import { emacs } from "./emacs.js"
import { rmrf } from "./rmrf.js"
import { sudoers } from "./sudoers.js"

export { emacs, emacsEgg } from "./emacs.js"
export { rmrf } from "./rmrf.js"
export { sudoers } from "./sudoers.js"

/** The eggs shipped with ritesh, for `createRite({ eggs })`. */
export const eggs: EggDef[] = [sudoers, rmrf, emacs]
