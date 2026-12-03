// riteshjs/games: snake and netris, full-screen in the terminal. Opt-in:
// createRite({ commands: [...games.commands()] }).
import type { CommandDef } from "./contracts.js"
import type { GameOptions } from "./games/input.js"
import { netrisCommand } from "./games/netris/command.js"
import { snakeCommand } from "./games/snake-command.js"

export type { GameOptions, Scores } from "./games/input.js"
export { netrisCommand } from "./games/netris/command.js"
export { snakeCommand } from "./games/snake-command.js"

/** `snake` and `netris`. Best scores go to `scores`, or localStorage per host and user. */
export function commands(o: GameOptions = {}): CommandDef[] {
  return [snakeCommand(o), netrisCommand(o)]
}
