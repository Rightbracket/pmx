# Mail rules

These are my rules for the agent that filters my mail.
Copy this file to `mail-rules.md` in the directory the agent runs from, and change it to suit you.

A rule is a plain sentence: what kind of mail it is about, and what to do with it.
The agent judges each message by its sender, subject and the start of its body, and a rule here goes before its own defaults.

What a rule can ask for:

- **spam**: move it to the Spam folder. This is what happens to anything judged spam unless a rule says otherwise.
- **trash**: move it to Trash.
- **move to a folder**: name the folder.
- **label**: name the label. The message stays where it is.
- **star**: the message stays where it is.
- **never spam**: leave it alone, whatever else it looks like.
- **unsure**: leave it alone and list it in the report, so I can decide.

## Spam

- Messages that are obviously promotional marketing are likely spam.

## Never spam

A message in a thread I wrote in (I replied to it, or it answers something I sent) is never spam.
The agent applies that by itself; it needs no rule here.

- Invoices, payment confirmations, order notifications, shipping notifications and order follow-up messages are never spam.

## Unsure

- Newsletters.
- Fundraising appeals.
- Automated event messages: code-hosting notifications, calendar reminders, and the like.

These three are here as examples of mail you may want your own rule for.
Replace "unsure" with what you want done, for example:

- Code-hosting notifications: label `Code`.
- Calendar reminders: move to the folder `Reminders`.
- Fundraising appeals: trash.
- Newsletters I never open: spam. The ones from `news@example.org`: never spam.
- Anything from my accountant: star.

## May the agent act without asking?

- No. Report what you would do and wait for my answer.

Change this to "Yes, for spam and trash" (or name the actions) once you trust the results.
