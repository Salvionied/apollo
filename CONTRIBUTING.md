# Contributing

Use Go 1.26.10 or newer. Before opening a pull request, run:

```bash
gofmt -w $(find . -name '*.go' -not -path './.worktrees/*')
go test -race ./...
```

Keep transaction and CBOR changes covered by deterministic tests. Backend
changes should include provider-response fixtures and should return errors
instead of panicking or silently accepting malformed data.

## Commit messages and the changelog

`CHANGELOG.md` is generated from commit subjects with
[git-cliff](https://git-cliff.org). Do not edit it in a pull request; CI rejects
the change.

Give the pull request a [Conventional Commits](https://www.conventionalcommits.org)
title, written for users of the library. If it has a single commit, give that
commit the same subject, because GitHub squashes under it instead of the title.

- `feat`, `fix`, `perf`, `refactor` and `revert` appear in the changelog, with
  the scope if there is one: `fix(ogmios): reject scripts without CBOR`.
- `docs`, `test`, `build`, `ci`, `chore` and `style` do not appear unless the
  change is breaking, which lists it under Changed.
- Mark a breaking change with `!`, and explain the migration in a
  `BREAKING CHANGE:` footer. The changelog copies the footer's first paragraph.

Prefer squash merges. A merge commit lists each of the branch's commits.

## Releasing

1. On a branch from an up-to-date master with tags fetched, run
   `make changelog VERSION=v2.4.0`.
2. Merge the result in a pull request titled `chore(release): v2.4.0`.
3. Tag the merge commit `v2.4.0` and push the tag, which starts the publish
   workflow.

The command rewrites the whole file, so running it again is safe. Entries older
than generation are kept in `changelog/history.md`; correct them there.
