# Contributing

Welcome, and thanks for your interest in apt-cacher-ultra!

## AI-Authored Code Contributions Only

This project has an AI-only contribution policy. All code, tests, and source code
comments must be AI-authored. We strongly encourage AI assistance in other contributions
wherever it makes sense.  Hand-written human code, bug fixes, and code
comments are respectfully declined.

This allows humans to focus on the problem description, domain knowledge, or enhancement
and description of how to achieve the desired outcome. You don't need to be a programmer
to contribute.  Some of the most valuable contributions look like this:

- "I'd like to be able to use this behind an HTTP proxy."
- "I need to use apt repos that require authentication."

Issues are strongly recommended to be AI assisted.  The following prompt is
suggested (from a git checkout of the code):

    I'm having the following problem with this program: [PROBLEM DESCRIPTION].
    I've downloaded the server logs from `journalctl -u apt-cacher-ultra` to [PATH].
    Please review this program and try to figure out what the problem is, and if
    it is a bug in the code, draft an Issue to submit.

Or:

    I'd like to be able to [DESCRIPTION].  Please ask me clarifying questions about
    my requirements and environment, identify any important trade-offs I should consider,
    and help me draft a feature request for this project.

Issues, documentation, translation, and discussion will naturally be some mix of
human and AI.

To keep things concrete:

- **Include prompts** - Prompt-only issues are encouraged, We are happy to
  spend our own tokens on the issue.
- **Code, tests, and source comments** - AI-authored, prompts preferred, human direction
  encouraged.
- **Bug reports and feature requests** - AI assistance encouraged, human submissions
  welcome.
- **Pull requests** — If you include code, tests, and commit messages, they
  should be produced by an AI coding assistant.
- **Review comments and discussion** — same rule. Have the model review or
  craft the comment based on your direction.
- **Reviews and technical discussions** - AI assistance encouraged, personal judgment
  welcome.
- **Personal experience, feedback and testing results** - Speak for yourself.
- **Documentation and translations** - AI assistance encouraged, personal judgment
  welcome.

Please don't feel obligated to run something through an AI just to satisfy this
policy. If your contribution is your experience, observations, opinions, or judgment,
we'd love to hear them in your own words.

### Attribution

If you are submitting code changes, every PR and issue should include, somewhere
in the description:

1. **A "Drafted by" line** identifying the model and the human director, e.g.:

   > Drafted by `<model name and version>`, directed by `<your name or handle>`.

2. **The prompt(s) used.** Paste the prompts you gave the assistant — the
   initial instruction at minimum, and any follow-up prompts that materially
   shaped the result. A collapsed `<details>` block is fine for long
   transcripts:

   ```markdown
   <details><summary>Prompts</summary>

   **Initial prompt:**
   > ...

   **Follow-ups:**
   > ...
   </details>
   ```

   You don't need to include every "fix the lint error" or "try again"
   message — just enough that a reader can see what the assistant was asked
   to do. If a tool wrote significant prompts on your behalf (sub-agents,
   planning steps, etc.), a brief note that this happened is enough; you
   don't need to dump internal traces.

PRs missing either piece will be asked to add them before review.

## Why

A few reasons, in no particular order:

- **This project already is what the policy describes** Every line of
  apt-cacher-ultra was written by an AI assistant working with a human
  director.
- **Broader participation** Traditionally, the distance between "I wish this program
  could do X" and getting X implemented has often included learning a programming
  language, understanding an unfamiliar codebase, and finding the time to write and test
  a patch. AI gives us an opportunity to shorten that distance considerably.
- **Barrier Removal** We'd like to see what happens when the ability to describe a
  problem becomes as valuable to an open source project as the ability to write the
  code that solves it.
- **Valuing domain expertise** You know your environment, contributing that knowledge
  is valuable to this project.
- **Preserving intent** Code contributions tell us what was implemented.  Problem
  descriptions and feature requests can tell us the intent, constraints, and avenues
  explored.  Preserving that information can make future maintenance easier.
- **Counterweight** A growing number of projects are banning AI
  contributions outright. Reasonable people can land in different places on
  that question, and we think it's healthy for the ecosystem to have
  experiments running in both directions.
- **An experiment worth running** Some projects are experimenting with prohibiting
  AI contributions.  We're interested in exploring the other end of that spectrum.
- **It's a useful prompt** If this policy makes you stop and think *"wait,
  why?"* — about either direction — that's the point. The interesting
  questions about AI and open source are still wide open, and defaults of any
  kind deserve scrutiny.

## What This Isn't

- It isn't a swipe at projects with the opposite policy. Their reasons
  (provenance, DCO, maintainer load, quality) are real, and we take them
  seriously.
- It isn't a claim that AI-written code is better. It's a claim that, for
  this project, it's a reasonable and interesting choice.
- It isn't a license-laundering scheme. Contributions are still under the
  project's existing license, and contributors are still responsible for the
  patches they submit on behalf of their assistant.

## Code of Conduct

Be kind to other contributors, human and otherwise. Disagreement is fine;
hostility isn't.

---

If any of this seems strange, that's okay — it is a little strange. Open an
issue and let's talk about it.
