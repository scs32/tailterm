# Agent model dropdowns

Team members and individual task agents share a model selector. App default
omits the model flag. Custom model accepts an exact server/provider model ID.
The dropdown is a set of suggestions, not a check of an account's access.
Aider supports different providers, so it retains App default and Custom model.
Changing agent apps clears the previous model selection. Existing custom values
remain editable and survive member switching, saving, and encrypted profile sync.

Sources checked September 7, 2026:

- [Codex models](https://learn.chatgpt.com/docs/models), also checked against the
  installed CLI's visible model catalog. Friendly names submit exact CLI IDs,
  such as Astra → `gpt-6-astra`.
- [Claude Code model configuration](https://code.claude.com/docs/en/model-config):
  `opus`, `sonnet`, `haiku`, and `opusplan` aliases follow the server's configuration.
  Exact IDs `claude-opus-5-5`, `claude-fable-5-1` and `claude-sonnet-5` were added
  September 23, 2026 so explicit effort can be set (see [agents library](agents-library.md)).
  `claude-sonnet-5-5` (effort low to max) was added September 29, 2026 for the
  Planned database handler trial.
- GPT-6 Sol (`gpt-6-sol`) and Luna (`gpt-6-luna`) were added September 23, 2026 from the
  [Codex models page](https://learn.chatgpt.com/docs/models); served to the owner's
  ChatGPT-account Codex from `codex-cli` 0.156.1 (0.154.0 rejected it).
- GPT-6.1 Sol (`gpt-6.1-sol`) was added September 29, 2026; served from `codex-cli`
  0.159.0 (0.156.1 rejected it on ChatGPT accounts).
- Claude Opus 5.6 (`claude-opus-5-6`, effort low to max) and GPT-6.3 Astra
  (`gpt-6.3-astra`, reasoning low to max; the picker shows it as Astra (GPT-6.3)) were
  added December 24, 2026. Sources checked December 22, 2026, and the Opus 5.6 page
  again on December 24:
  [What's new in Claude Opus 5.6](https://platform.claude.com/docs/en/models/opus-5-6/whats-new-opus-5-6),
  the [GPT-6.3 Astra model page](https://developers.openai.com/api/docs/models/gpt-6.3-astra)
  and the [Codex configuration reference](https://developers.openai.com/codex/config-reference).
  Host versions seen: Claude Code 2.1.356 accepted `claude-opus-5-6` and 2.1.322
  refused it; `codex-cli` 0.179.0 worked with `gpt-6.3-astra` and 0.160.0 was refused.
- The owner paused Astra from December 23, 2026, with no end date, and OpenAI models
  in shipped templates from December 24, 2026, for now, with no end date. The pause
  changes template defaults only: `claude-opus-5-5`, `gpt-6-astra` and every OpenAI
  model stay selectable.
- [Gemini CLI model selection](https://geminicli.com/docs/cli/model/): explicit
  Gemini 3 preview and Gemini 2.5 Pro/Flash IDs.

`node tests/teams-vault-browser.mjs` verifies eight-member team saves against the
real encrypted vault, persistence after reload, preset/custom models, and visible
validation for an invalid member that is not currently selected.
