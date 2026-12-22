# messages

See README.md for what this repository holds.

## Skills

- This package's skill is `messages` and neozp's design rules are the `neozp` skill: `.claude/skills/<name>/SKILL.md` for Claude Code, with identical copies at `.agents/skills/<name>/SKILL.md` for Gemini and agy. Read both before you write or review code here.
- Update this package's skill in the same pull request as any exported API change, in both copies, and add each new release tag to its line "Release tags this skill is written for:". CI fails otherwise (neozp's `tools/agents/check`); before pushing a tag, run `<neozp checkout>/tools/agents/check -release <tag> .` from this repository.
- `.claude/skills/neozp/`, `.agents/skills/neozp/` and `.agents/rules/neozp.md` are vendored from epistemer/neozp with its `tools/skills/sync`: change them there.
- The skills of the neozp packages this one uses are in their own repositories: [auth](https://github.com/epistemer/auth/blob/main/.claude/skills/auth/SKILL.md), [cfgx](https://github.com/epistemer/cfgx/blob/main/.claude/skills/cfgx/SKILL.md), [errors](https://github.com/epistemer/errors/blob/main/.claude/skills/errors/SKILL.md), [i18n](https://github.com/epistemer/i18n/blob/main/.claude/skills/i18n/SKILL.md). Read the ones your change touches.

@.agents/rules/neozp.md
