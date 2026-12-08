# Roadmap

| Feature | GroupMe → Beeper | Beeper → GroupMe |
|---|---|---|
| Group and DM text | ✅ | ✅ |
| Formatting | Plain text | Flattened to plain text |
| Replies | ✅ | ✅ |
| Mentions | ✅ | ✅ |
| Images and GIFs | ✅ | ✅ |
| Stickers | ✅ Tenor, GIPHY and emoji pack stickers | ✅ Emoji pack stickers natively, others as images; emoji packs can be imported |
| Video | ✅ | ⚠️ Uploads, but GroupMe can't play it back |
| Voice notes | ✅ | ✅ |
| Files | ✅ Groups only | ✅ Groups only |
| Media captions | ✅ | ✅ |
| Locations | ✅ | ✅ |
| Direct media | ✅ Images, videos, voice notes, group files and avatars | N/A |
| Emoji reactions | ⚠️ Push events, reconciled on reconnect | ✅ |
| Custom reaction icons | ❌ | ❌ |
| Polls | ✅ Active polls; reminders and results as text | ⚠️ Voting only; no creation or vote withdrawal |
| Group name, description and avatar | ✅ | ✅ Main groups; no avatar removal |
| Group creation | N/A | ✅ Members must be GroupMe contacts |
| Group membership | ✅ | ❌ |
| User profiles | ✅ | ❌ |
| History backfill and catch-up | ✅ | N/A |
| Contacts and new DMs | ✅ | ✅ Known contacts |
| DM message requests | ✅ | ✅ |
| Edits | ✅ Live and recent reconnect updates | ✅ Groups and DMs; 15-minute window; text/captions only |
| Individual message deletion | ✅ | ✅ |
| Typing notifications | ✅ Groups and DMs | ⚠️ Start pulses; SDK does not refresh sustained typing |
| Read receipts | ✅ Own checkpoints and DM seen | ✅ Public reads and DM seen; private reads need SDK support |
| Whole DM conversation deletion | ✅ Deletion and reappearance | ✅ Deletion and reappearance |
| User blocking | ⚠️ Outgoing block state on DM metadata refresh/reconnect | ✅ Block and unblock in DMs; no spam reporting |
| Wrapper wake-up notifications | ⚠️ FCM registration implemented from Android APK; live delivery unverified | N/A |

Groups have no delete-for-self operation equivalent to deleting a DM
conversation.
