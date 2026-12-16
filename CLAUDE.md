# messages

See README.md for what this repository holds.

## Skills

- This package's skill is `.claude/skills/messages/SKILL.md` and neozp's design rules are `.claude/skills/neozp/SKILL.md`; Claude Code loads both in every session here, on a laptop or in the cloud. Identical copies for agy are in `.agents/skills/`, and `GEMINI.md` points Gemini to them. CI fails when the copies differ.
- Update this package's skill in the same pull request as any public API change, and copy it to `.agents/skills/messages/` and `skills/messages/SKILL.md`. `.claude/skills/neozp/` is vendored from epistemer/neozp: change it there.
- The skills of the neozp packages this one uses are in their own repositories: [auth](https://github.com/epistemer/auth/blob/main/.claude/skills/auth/SKILL.md), [cfgx](https://github.com/epistemer/cfgx/blob/main/.claude/skills/cfgx/SKILL.md), [errors](https://github.com/epistemer/errors/blob/main/.claude/skills/errors/SKILL.md), [i18n](https://github.com/epistemer/i18n/blob/main/.claude/skills/i18n/SKILL.md). Read the ones your change touches.
