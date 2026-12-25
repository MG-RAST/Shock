
## Authentication and Authorization:

Shock supports multiple forms of Authentication via plugin modules. Credentials are cached for 1 hour to speed up high transaction loads. Server restarts will clear the credential cache.

### Globus Online 
In this configuration Shock locally stores only uuids for users that it has already seen. The registration of new users is done exclusively with the external auth provider. The user api is disabled in this mode.

Examples:

    # globus online username & password
    curl --user username:password ...

    # globus online bearer token 
    curl -H "Authorization: OAuth $TOKEN" ...


<br>

# OAuth

TODO: add documentation



# Service accounts

`[Auth] service_tokens_file` names a file (mode 0600) with the keys of other services, one per line:

```
# <name> <sha256 of the secret, 64 hex digits> [from=<address or network>,...]
gowe      <sha256>
ragstack  <sha256>  from=10.1.2.3,10.7.0.0/16
ragstack  <sha256>
```

    # a new secret; the service sends it as "Authorization: Bearer <secret>"
    (umask 077; printf 'shocksvc_%s' "$(openssl rand -hex 32)" > gowe.secret)
    sha256sum < gowe.secret

* The file is read again within about 20 seconds of a change, without a restart. Removing a line ends the use of that key and of the download URLs made with it; transfers already running go on. Replace the file in one step (write a new one, then `mv`). If the new file has an error, has no keys at all, or is missing, **the keys in force stay valid** and the error is logged every minute until it is corrected.
* A name can have several keys, so a key can be replaced without an interruption: add the new one, change the service, remove the old one.
* With `from=` a key works only from those addresses. A download URL (`?download_url`) made with it works from anywhere, once, for a month. Behind a reverse proxy set `trusted_proxies`, or every client seems to have the proxy's address.
* `GET /service-keys` (admin) lists the keys with their last use and the addresses they were used from. A key is shown by the first 12 digits of its hash. The first use from a new address is logged.
* Keys have no end date.

# OpenID Connect (e.g. Google)

With `[Auth] oidc_providers` Shock accepts ID tokens of the providers listed there:

```ini
[Auth]
oidc_providers=google https://accounts.google.com 1234.apps.googleusercontent.com
```

    curl -H "Authorization: Bearer $ID_TOKEN" ...

* The client (`shock-client`, see below, or a web page) does the login with the provider and sends the **ID token**, not the access token. Shock has no login page. The client is also the one to check the `nonce`.
* The token must be made for one of the configured client ids and for nothing else (`aud`, `azp`), be signed with RS256 by the provider, and not be expired. Shock checks it with the provider's public keys; the token is not sent anywhere. Known keys are used for up to 48 hours while the provider cannot be reached.
* The user is named `<sub>@<label>`, e.g. `110169484474386276334@google`. `sub` is the provider's permanent id of the account; email addresses are not used. No other auth method can log in a name ending in `@<label>`, so do not change a label once it is in use.
* By default only accounts with a user record here can log in: one that was granted access to a node under that name, or one that was linked to another account (also after the link was removed). `oidc_signup=true` admits every account of the provider, and for Google that is anybody.
* An issuer with `http://` is accepted only on a loopback address, for tests.

## Logging in with shock-client

`shock-client` does the login in the browser and keeps the ID token for its other commands.

1. In the [Google console](https://console.cloud.google.com/auth/clients) create a client of type **Desktop app**, add its client id to `oidc_providers`, and give the users its JSON file. They save it as `client.json` in the `shock-client` directory of their configuration directory (Linux: `~/.config`, macOS: `~/Library/Application Support`, Windows: `%AppData%`) or name it with `--client_file`. For another provider write `{"issuer": "https://...", "client_id": "...", "client_secret": "..."}`; the provider must accept `http://127.0.0.1:<any port>/callback` as redirect URI and support PKCE.
2. Set `account_links=true` if users shall link the login to their BV-BRC account (see below).
3. Log in:

```bash
export SHOCK_URL=https://shock.example.org:7446
shock-client link --token_file=bvbrc-token   # once: log in with Google and link that login to the BV-BRC account
shock-client login                           # from then on
shock-client whoami
shock-client logout
```

* The login is valid for as long as the ID token, with Google one hour; there is no renewal without the browser. It is kept in `login.json` in the same directory, readable by the user only, and `shock-client` sends it only to the server it was made for. The provider ties an ID token to the client id, though, not to a server: use a client id of its own for every Shock server, or whoever runs one of them could use the logins of its users on the others.
* When the login has expired, commands stop with an error until `login` or `logout`.
* `link` shows the name and email address of the login and asks before it links. Say no if it is not yours. Do not share the login address that is printed: whoever opens it can finish the login with another account.
* The ID token contains the name and email address of the account. Shock stores the name, not the address.
* `logout` removes the file. The ID token itself stays valid until it ends.
* The browser must run on the same machine. When working over ssh, choose a port with `--login_port=8400 --no_browser`, connect with `ssh -L 8400:127.0.0.1:8400 ...`, and open the address that is shown in the local browser.
* The secret of a Desktop app client is not confidential according to Google, but do not publish the file without need.

# Linked accounts

With `[Auth] account_links=true` a person who has several logins (BV-BRC, an OpenID Connect provider) can use them as one account.

    # the caller's account and the logins linked to it
    curl -H "Authorization: OAuth $BVBRC_TOKEN" <shock-api>/user

    # link a Google login to the BV-BRC account; log in with Google right before
    curl -X POST -H "Authorization: OAuth $BVBRC_TOKEN" -H "Link-Authorization: Bearer $ID_TOKEN" <shock-api>/user/links

    # separate them again
    curl -X DELETE -H "Authorization: OAuth $BVBRC_TOKEN" <shock-api>/user/links/110169484474386276334@google

* The login in `Authorization` is the main account: new nodes belong to it, whichever login is used. The account has the rights of all its logins.
* The login in `Link-Authorization` must be an OpenID Connect one, with an ID token issued within the last 10 minutes. A BV-BRC login can only be the main account.
* Nodes and ACLs are not changed. After unlinking, each login has again what is owned by or granted to its own name, and can still log in by itself.
* Admin rights are not shared: they apply only to a login whose own name is in `[Admin] users`. Delegates and service accounts cannot be linked.
* A link stays until it is removed, also when the tokens it was made with have expired. So whoever gets hold of a token of a user can link a login of their own to that user's account and keep access to it. In the same way an ID token stolen within 10 minutes of its login can be used to make that login part of somebody else's account, which then owns what is uploaded with it. After a token was lost, look at `GET /user`: the account should be your own, and logins that are not yours should be removed. Removing a link does not undo what was done through it: check the owner and ACLs of your nodes too. Download URLs that were already made stay valid. An admin can remove any link. Every change is in the log ("account link added").
* Links are kept in the `Users` collection. Starting the server with `--reload` drops them with the rest of the database. Do not use links with several servers on one database: a server learns of a change made by another only when its cached logins expire.
* A linked account is as safe as the weakest of its logins.

# Personal API keys

With `[Auth] api_keys=true` users can make keys with which their own programs log in as them, without a browser and without a token that ends after an hour.

    # make a key: valid for 90 days, for reading only
    curl -X POST -H "Authorization: OAuth $BVBRC_TOKEN" "<shock-api>/user/keys?name=laptop&days=90&read_only=true"
    curl -H "Authorization: OAuth $BVBRC_TOKEN" <shock-api>/user/keys                 # list them
    curl -X DELETE -H "Authorization: OAuth $BVBRC_TOKEN" <shock-api>/user/keys/<id>  # revoke one

    curl -H "Authorization: Bearer shockkey_..." <shock-api>/node                     # use one

or with `shock-client`, which writes the key to a file that only the user can read:

```bash
shock-client create_key --token_file=bvbrc-token --days=90 --read_only --key_file=laptop.key laptop
shock-client keys --token_file=bvbrc-token
shock-client query --token_file=laptop.key
shock-client delete_key --token_file=bvbrc-token <id>
```

* The secret (`key`) is shown once, in the answer to `POST`. Shock keeps only its sha256. If it is lost, make a new key.
* `days` is 1 to 365, 365 if not given. Nobody is reminded: `GET /user/keys` shows when a key ends and when and from which address it was last used. An expired key is listed for 30 more days. A login can have 20 valid keys.
* A key works for this Shock server only, for BV-BRC jobs or other services it is of no use.
* With `read_only=true` only GET and HEAD requests are accepted; others get 403, and so does `?download_post`. Such a key can still make download URLs (`?download_url`), and the first download by `size` index notes that index in the node, as for every reader.
* A key belongs to the login it was made with and has the rights that login has at the time of use, those of linked accounts included. Two things need a login and not a key: making, listing and revoking keys, and changing account links.
* A key never has admin rights, also not that of an admin. Service accounts and delegates cannot have one; they use `service_tokens_file`.
* Revoking works at once, also for download URLs made with the key; transfers already running go on. With several servers on one database the others learn of it only when their cached logins expire (`cache_timeout`).
* A key does not depend on the token it was made with. So whoever gets hold of a token of a user can make a key and keep access for up to a year. After a token was lost look at `GET /user/keys` and revoke what is not yours. A key also stays valid when the account is closed at BV-BRC or Google.
* An admin can list the keys of a user with `GET /user/keys?username=<name>` and revoke any. Making and revoking is in the log ("api key added", "api key revoked").
* Keys are kept in the `APIKeys` collection. Starting the server with `--reload` drops them with the rest of the database.
* Switching `api_keys` off suspends the keys; it does not revoke them. They work again when it is switched on.
* Behind a reverse proxy set `trusted_proxies`, or every key seems to be used from the proxy's address.
* Send keys over https only.

# Basic access authentication

While not recommended for production, basic auth can be useful for testing and development. Users are stored with their username and password in the mongo database.

Enable with basic auth using:

`shock-server --basic=true --users=admin`

Users listed under `--users` are only users with admin rights !

Add normal user to database:
```bash
docker exec -ti test_shock-mongo_1 mongo

use ShockDB;
db.Users.insert({ username: "user1", password: "secret"}) 
db.Users.findOne()

or update password
db.Users.findOne({ username: "user1"})
db.Users.update({ username: "user1"}, { $set : {password: "newsecret" }}) 

```

For each user create base64-encoded credentials that can be used to access Shock.
```bash
echo -n 'user1:secret' | base64
curl -H 'Authorization: dXNlcjE6c2VjcmV0'  <shock-api>/node...
```

## --debug-auth=true
For testing and debugging purposes, the server supports disabling all access control via `--debug-auth=true`.



