# Running MongoDB for Shock

Shock uses the official MongoDB Go driver (v2). It works with MongoDB 4.4 and later and is tested with
MongoDB 5.0 and 9.0. New installations should use MongoDB 9.0 (Community Server).

## Configuration

```ini
[Mongodb]
hosts=127.0.0.1:27017        # comma-separated host:port list
database=ShockDB
user=shock                   # optional; authenticates against the Shock database
password_file=/path/to/mongo.pw   # preferred over password=; file mode 0600
attribute_indexes=           # comma-separated attribute names to index
```

- With `user` set, Shock authenticates against `database` (SCRAM-SHA-256). A wrong password stops the server at
  startup with an `authentication failed` error. An unreachable server is retried with backoff.
- `password_file` is read once at startup; surrounding whitespace is ignored. Keep secrets out of `password=`.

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
