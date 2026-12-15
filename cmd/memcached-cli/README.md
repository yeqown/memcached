## memcached-cli

The memcached-cli is a simple command line interface to memcached.

### Installation

Requires Go 1.26 or newer:

```bash
go install github.com/yeqown/memcached/cmd/memcached-cli@latest
```

### Features

#### Context Management
- Manage multiple memcached instance configurations
- Support create, delete, switch, and view contexts
- Each context contains:
  - Unique identifier
  - List of server addresses
  - Connection pool settings
  - Timeout configurations
  - SASL authentication info

#### Data Operations
- Basic Operations
  - get/gets: retrieve data
  - set/add/replace: store data
  - delete: remove data
  - incr/decr: increment/decrement values
  - touch: update expiration time
  - cas: atomic updates

#### Interactive Mode
- REPL interactive command line
- Command auto-completion
- Syntax highlighting
- Command history
- Help information display

### Usage

```bash
# Context Management
memcached-cli ctx create dev --servers="localhost:11211" --pool-size=5 # create a new context
memcached-cli ctx list    # list all contexts
memcached-cli ctx use dev # switch to context
memcached-cli ctx current # print current context

# Data Operations with current context
memcached-cli kv set mykey myvalue # set a key-value pair
memcached-cli kv get mykey         # get a key-value pair
memcached-cli kv delete mykey      # delete a key-value pair

# Data Operations with specific context
memcached-cli --context=prod set mykey myvalue

# other commands
memcached-cli version
memcached-cli flushall

# Interactive Mode
memcached-cli
```

You can use `memcached-cli -h` to see all available commands and options.

### Command history

In the REPL, type a command and a key prefix such as `get user:`. The menu
shows up to five distinct keys from past `get` commands, most recent first.
Keep typing to narrow the matches. Press Tab to select a key, Tab or the arrow
keys to cycle through matches, and Enter to run the command. Completion only
suggests keys, so typing a `set` value never brings up previous values.
The completion index keeps the most recent 10,000 key occurrences by
default. `history enable -m 500` changes this to 500 without deleting
older records from the history file.

Use `history` to browse one screen at a time. Add text to search commands and
arguments by substring. The search is case-sensitive. Use `-p` to select a
page and `-n` to request fewer rows. Long entries are shortened to fit the
terminal width.

```text
>>> history
>>> history user:
>>> history user: -p 2
>>> history get user: -n 5
>>> history --since "2026-01-01 09:00:00" --until "2026-01-01 10:00:00"
>>> history --help
```

The standalone `memcached-cli history` reads the same file and prints the
latest 100 entries by default. Use `memcached-cli history -k user: -n 10`
to filter its output.

Recording is enabled by default. Command arguments, including `set` values,
are saved in plain text in `~/.memcached-cli/.history`. Run `history disable`
before entering sensitive data and `history enable` to resume recording.
These settings apply immediately and persist across sessions. Disabling
history leaves existing entries on disk.
