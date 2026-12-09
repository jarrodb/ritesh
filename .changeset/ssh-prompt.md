---
"riteshjs": patch
---

Server: `hop.SSHOptions.Prompt` lets an ssh server ask for a password or keyboard-interactive answers on the session's own terminal, after the sensor's own methods. Answers are not echoed, kept, or logged; ^C or ^D at a prompt ends the login.
