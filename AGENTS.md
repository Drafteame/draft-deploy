# Phase 3 agent instructions

- Never execute a deploy or any AWS mutation without explicit approval from the user in the current conversation.
- Real AWS validation runs serially against `platform-test dev`, only in Task 11 and only after explicit approval.
- Code agents use fakes and must not call AWS. Keep shared models, interfaces, and orchestration under one responsible agent.
- Every task must use its own branch/worktree, modify only its assigned files, and finish with a small commit, behavior description, test results, and out of scope items.
- Integration branch: `phase-3-integration`, based on PR #2 HEAD `02eeb1b717707d38f72e563ec71e1040d6e95431`.
- Before integrating work after PR #2 merges, update this branch from the new PR HEAD and resolve differences there.

## Task 0 contract ownership

Task 0 owns the shared HTTP controller models and interfaces. Later tasks must consume those contracts instead of redefining them. The controller order is:

`validate → observe → complete Lambdas → ensure manual stage and permissions → reimport → create deployment → promote`.

Partial failures must report what changed, especially when Lambda aliases changed but the API was not promoted.
