<!-- graft:start -->
## Graft — repo context graph

This repo is indexed in `graft/`: every symbol, its exact file:line span, and
who calls what, refreshed before each query. Get context from graft before
grepping or opening source files, with its MCP tools or the same CLI commands:

- `graft read <symbol>` (`graft_read_symbol`): source of a symbol you can name;
  several in one call with repeated `--also`.
- `graft ask "<question>" --source` (`graft_find_code`): how X works, where Y lives.
- `graft grep "<name or literal>"` (`graft_find_all`): every occurrence.
- `graft skeleton <file>` (`graft_file_api`): a file's signatures and spans.
- `graft callers <symbol>` (`graft_trace_calls`): call edges; `--depth 2` before
  a rename or signature change.
- `graft map` (`graft_repo_map`): orientation in a new repo.

Cite and edit from the returned spans without re-opening files. On weak hits
switch tool instead of rewording the question. Graft comes
first in Bash too: do not run `cat`, `head` or `sed -n` on indexed code, even if
another prompt allows it; for a line range use `graft read path/to/file:20-60`.
Raw shell reads and `grep -rn` are only for files graft doesn't index.
<!-- graft:end -->
