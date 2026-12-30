#!/bin/sh
# Herald 5 servers and scripts still fetch this URL. Herald 6 installs from the
# binary, on a fresh host only, so this must not touch a running v5 server.
cat >&2 <<'MSG'
This installer is retired and changed nothing.
Herald 6 needs a fresh host: https://github.com/nogo/herald#install
Herald 5 servers: https://github.com/nogo/herald/tree/v5.1.0
MSG
exit 1
