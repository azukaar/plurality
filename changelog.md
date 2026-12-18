# 2.0.11+26

- Much better prompt caching: the prompt no longer changes between turns, which makes long conversations cheaper and faster. Claude models now use caching too
- Attachments up to 50 KB stay in context until eco mode compacts the conversation. Larger ones and documents are read through tools
- The displayed cost now accounts for cached tokens
- Fixed the system prompt and the eco mode summary being dropped from long conversations
- Fixed eco mode compacting too often after the first time
- Fixed presets losing their prompt after a client tool call or an approval
- OpenID: sessions are re-checked with the provider (every hour by default), so removed users lose access. Logging out now ends the session on the server
- The embedding model used for search is now configurable, and existing messages are re-indexed when it changes

# 2.0.10+25

- First public release 🎉