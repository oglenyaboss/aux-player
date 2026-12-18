# Recurring findings

Defect classes caught more than once in review. Include this file in review briefs and check new provider/TUI briefs against these traps.

1. **Stale async callbacks across source/session switches.** Background fetches, boot probes, picker suggestions, and save completions must carry a session/generation guard (or cancel on switch) so a response from the previous music source cannot overwrite state or trigger playback after switching sources.
2. **Profile/config isolation for credentials and caches.** Credential and session files must stay scoped to the active `--config` profile directory rather than sharing a single global default path across profiles.
3. **Display prefixes vs wire/service IDs.** Keep UI/internal prefixes (e.g. `AUX:` / provider-qualified keys) strictly at the UI/routing boundary; strip or map them before sending IDs to upstream service APIs or persisting provider-native references.
