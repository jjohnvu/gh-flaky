# gh-flaky

[![CI](https://github.com/jjohnvu/gh-flaky/actions/workflows/ci.yml/badge.svg)](https://github.com/jjohnvu/gh-flaky/actions/workflows/ci.yml)

A [GitHub CLI](https://cli.github.com/) extension that finds flaky CI jobs in a repository: jobs that fail and then pass on the **same commit**, and how much CI time they waste.

> Status: early development.

## Install

```sh
gh extension install jjohnvu/gh-flaky
```

## Usage

```sh
gh flaky                      # current repo, last 30 days
gh flaky --repo owner/name --days 14
```

## License

[MIT](LICENSE)
