# xalgo

xalgo answers questions about X's open-source For You feed algorithm, [x-algorithm](https://github.com/xai-org/x-algorithm), from its source code.
It searches a local, pinned clone of the repository, sends the matching code to a model, and prints an answer that cites `path:line` for each claim.
When no code matches a question, xalgo says so and asks no model.

xalgo is one Go program with no third-party modules.
It touches the network only in `xalgo sync` and in model calls.

## Install

Build it with Go 1.22 or later:

```sh
go build -o xalgo .
```

git must be on `PATH`.

## Commands

| Command | Does |
| --- | --- |
| `xalgo sync [-n]` | Clones x-algorithm into the data folder, or fetches it, and pins its newest commit. `-n` shows the plan. |
| `xalgo status` | Shows the data folder, the pinned commit and the previous pin. |
| `xalgo search [-k N] [-text] TERMS` | Lists the code that matches TERMS, with scores and matched terms. Calls no model. |
| `xalgo ask [-k N] [-n] QUESTION` | Answers QUESTION from the best N snippets (default 8). |
| `xalgo why [-k N] [-n] DESCRIPTION` | Maps what happened to a post (low reach, a post behind an interstitial) to the weights, scorers, filters and visibility rules in the code. |
| `xalgo changes [-n] [-notable] [FROM] [TO]` | Explains what changed between two commits. FROM defaults to the previous pin and TO to the current pin. `-notable` summarises only the README's Notable Updates between them. |

Every command takes `-o json`.
Errors in JSON have the form `{"error": {"code", "message", "hint"}}`.
`-n` on `ask`, `why` and `changes` prints what would be sent to the model and calls none.
It needs no provider.

FROM and TO take any commit or ref the clone knows, such as `HEAD~10` or a commit id.

## Examples

Pin the newest commit, then look at the code that matches a question:

```sh
xalgo sync
xalgo search "how are action weights combined into a score"
```

Ask a question:

```sh
xalgo ask "how are action weights combined into a score"
```

The answer ends with the snippets it was given and a warning for any citation that points outside them.

Explain a post's situation:

```sh
xalgo why "my post with a photo was shown behind a sensitive media warning"
```

See what changed since the last sync, or between two commits:

```sh
xalgo sync
xalgo changes
xalgo changes HEAD~20 HEAD
```

## Environment

| Variable | Meaning |
| --- | --- |
| `XALGO_PROVIDER` | `openai` for any OpenAI-compatible chat endpoint, or `anthropic` for the Anthropic Messages API. Unset means no provider. |
| `XALGO_MODEL` | Model name. Required with a provider. |
| `XALGO_API_KEY` | API key. Required for `anthropic`, optional for a local OpenAI-compatible server. |
| `XALGO_BASE_URL` | Endpoint base URL. Defaults to `https://api.openai.com/v1` for `openai` and `https://api.anthropic.com` for `anthropic`. |
| `XALGO_HOME` | Data folder. Defaults to `$XDG_DATA_HOME/xalgo`, else `~/.local/share/xalgo`. |
| `XALGO_REPO_URL` | Repository that `sync` clones. Defaults to `https://github.com/xai-org/x-algorithm.git`. |

xalgo reads the key from the environment for each request.
It never writes the key to a file or prints it.

For example, a local OpenAI-compatible server:

```sh
export XALGO_PROVIDER=openai
export XALGO_BASE_URL=http://127.0.0.1:8080/v1
export XALGO_MODEL=local-model
```

## Exit status

| Code | Meaning |
| --- | --- |
| 0 | Done. |
| 1 | Failed, including a question with no matching code. |
| 2 | Usage error. |

## How it works

`sync` keeps a full git clone in `DATA/x-algorithm`, checked out at the pinned commit.
`DATA/state.json` holds the pinned commit and the previous pin.

Retrieval reads the checked-out tree.
It skips hidden folders, `vendor`, `third_party`, `node_modules` and build output, binary files, data files and files over 512 KiB.
Every other text file counts, in any language: Rust, Python, Scala, Java, C++, CUDA, Thrift, Markdown and the rest.

1. Each file is cut into chunks of 40 lines that overlap by 10.
2. Text is split into terms at every non-identifier character, at underscores, at case changes and at letter-digit boundaries.
   `FAVORITE_WEIGHT` gives `favorite`, `weight` and `favoriteweight`.
   The file's path counts as part of each chunk.
3. Terms are lower-cased and lightly stemmed, so `score`, `scores`, `scored` and `scoring` match.
4. Question words such as "how", "the" and "my" are dropped.
5. Chunks are ranked by BM25 (k1 = 1.2, b = 0.75) over the question's terms.
   At most two chunks per file are kept, without overlap.

`xalgo search` prints each chunk's score and matched terms, so a ranking can be checked by hand.

`ask` sends the top chunks with line numbers and tells the model to use only them and to cite `path:line`.
If no chunk matches at least two of the question's terms (one for a one-word question), `ask` stops with `nothing_found`.
After the answer, xalgo checks each `path:line` citation against the chunks it sent and marks it verified or not.

`why` works like `ask`, with a different instruction and a few extra terms (weight, scorer, filter, visibility, interstitial, label, drop, rule) at a lower weight, so that retrieval leans towards ranking and filtering code.

`changes` reads the commit list, the changed files and the patch between FROM and TO from the clone.
It also compares the "Notable Updates" section of `README.md` at both commits and keeps the entries that are new or reworded.
The patch sent to the model is capped at 80 KiB in all and 8 KiB per file.
Source files come before tests and fixtures, smaller patches first.
Every file left out or cut short is listed in the output.

## Tests

```sh
go vet ./...
go test ./...
```

The tests build a small fake x-algorithm repository with git in a temporary folder, use their own `HOME` and data folder, and replace the model with an `httptest` server.
They reach no network.

## License

MIT. See [LICENSE](LICENSE).
