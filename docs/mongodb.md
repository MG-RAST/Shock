# Running MongoDB for Shock

Shock uses the official MongoDB Go driver (v2). It works with MongoDB 4.4 and later and is tested with
MongoDB 5.0 and 9.0. New installations should use MongoDB 9.0 (Community Server).

## Configuration

```ini
[Mongodb]
hosts=127.0.0.1:27017        # comma-separated host:port list, or a mongodb:// / mongodb+srv:// URL
database=ShockDB
user=shock                   # optional; authenticates against the Shock database
password_file=/path/to/mongo.pw   # preferred over password=; file mode 0600
attribute_indexes=           # comma-separated attribute names to index
```

- With `user` set, Shock authenticates against `database` (SCRAM-SHA-256). A wrong password stops the server at
  startup with an `authentication failed` error. An unreachable server is retried with backoff.
- `password_file` is read once at startup; surrounding whitespace is ignored. Keep secrets out of `password=`.
- `user` without a password (no `password`, no `password_file`) authenticates with an empty password, which
  normally fails at startup. The older mgo-based Shock skipped authentication in that case; remove `user` to
  connect without authentication.
- `hosts` may be a connection URL, e.g. `mongodb://h1:27017,h2:27017/?replicaSet=rs0` or
  `mongodb+srv://cluster.example.org/`. URL options (replica set, TLS, timeouts, ...) are applied. Shock still
  uses `database` for its data; the database in the URL path only selects where URL credentials authenticate
  (default `admin`).
  - With `user` set, `user` and the password replace any credentials in the URL and authenticate against
    `database`, as above.
  - Without `user`, credentials in the URL are used (`mongodb://shock@h1/ShockDB`); a `password_file` or
    `password` replaces the password of the URL, so the secret can stay out of the URL.
  - The password of a URL is masked when the configuration is printed or logged.
- Index creation at startup (and on `--reload`) fails the start if MongoDB rejects an index, e.g. an invalid
  `attribute_indexes` name. Empty entries (`a,,b`, a trailing comma) are ignored.

## MongoDB 9.0 under Apptainer (no Docker daemon)

Steps below were run against `docker://mongo:9.0` (mongod 9.0.8). Replace the directories with your own.

```bash
M=/srv/shock/mongo            # database files
PW=/srv/shock/conf/mongo.pw   # password file, mode 0600

# 1. start mongod with authentication, bound to loopback only
apptainer instance start -B $M,$(dirname $PW) docker://mongo:9.0 shock-mongo
apptainer exec instance://shock-mongo mongod --auth --bind_ip 127.0.0.1 --port 27017 \
    --dbpath $M --logpath $M/mongod.log --fork

# 2. create an admin user and the Shock user (the first user may be created over localhost without auth)
apptainer exec instance://shock-mongo mongosh --quiet --port 27017 --eval "
  const pw = require('fs').readFileSync('$PW','utf8').trim();
  db.getSiblingDB('admin').createUser({user:'admin', pwd: pw, roles:['root']});
  db.getSiblingDB('admin').auth('admin', pw);
  db.getSiblingDB('ShockDB').createUser({user:'shock', pwd: pw,
    roles:[{role:'readWrite',db:'ShockDB'},{role:'dbAdmin',db:'ShockDB'}]});"
```

- `dbAdmin` is needed for index creation and for `--reload`, which drops and rebuilds the Shock database.
- Use separate passwords for `admin` and `shock` in production; the example reuses one file for brevity.
- Stop: `mongod --dbpath $M --shutdown` (inside the instance), then `apptainer instance stop shock-mongo`.

## Backups

- `mongodump --host 127.0.0.1:27017 --username admin --authenticationDatabase admin --db ShockDB --out <dir>`
  (password via `--password` prompt or a config file), plus a copy of the Shock data directory.
- Every node also has a `<id>.bson` sidecar next to its data file, so nodes can be rebuilt from the data directory
  with `--reload` (see migration.md). Users and preauth entries are only in the database.

## Upgrading from an older Shock / MongoDB

Older Shock versions used the mgo driver, which cannot talk to MongoDB 6.0 or later. To move an existing
installation to MongoDB 9.0 without upgrading MongoDB through every major version, see migration.md.
