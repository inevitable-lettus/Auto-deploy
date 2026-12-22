# The rollback bug, and how to avoid it

## What goes wrong

The original deployer decides what to do with one question: **is the newest tag newer than the running one?**

1. Version A is running. Tag B is pushed and deploys successfully.
2. B turns out to be bad, so someone rolls back by hand. A is running again.
3. On its next run the deployer sees B, newer than A, trusted, and with no failure recorded.
4. It deploys B again.

A tag is marked failed only when its **deploy** fails. B deployed fine; a person rejected it later, and nothing recorded
that. The deployer cannot tell "B is new" from "B was here and was removed".

## Possible fixes

| Option | How it works | Weak point |
| --- | --- | --- |
| **1. Mark on rollback** | The rollback command records B as rejected | A rollback done any other way is still undone |
| **2. Remember the highest tag deployed** | Only a tag newer than any tag ever deployed counts as new | Needs a separate way to deploy B again on purpose |
| **3. Pause on rollback** | A rollback stops automatic deploys until someone resumes them | The fix cannot deploy by itself, which is bad when the server cannot be reached |

## Recommendation: 2, plus the record from 1

- The tool keeps its own record of the highest tag it has deployed. A rollback changes the running version, never this
  record. B is therefore not new, however the rollback was done.
- The tool's rollback command also records B as rejected, so status and reports can say why it is not running.
- The next tag, C, is newer than the record, so the fix still deploys by itself.
- Deploying B again needs an explicit retry command.
- The record must be updated as soon as a deploy goes live, not at the end of the run. It must also count releases
  deployed by hand.

## Tests the new tool needs

1. Deploy B, roll back with the tool, run again: A stays.
2. Deploy B, put A back **without** the tool, run again: A stays.
3. After a rollback, push C: C deploys.
4. After a rollback, retry B on purpose: B deploys.
5. The run is killed just after B goes live, then A is put back: A stays.

## Still not solved by this

- Database changes made by B are not undone. A must be able to run with them.
- A rollback still needs access to the server. A signed "roll back" instruction sent through git could solve that later.
