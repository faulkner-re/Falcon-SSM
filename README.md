# Falcon Static Site Manager

Manage your Caddy Webserver and Static Website Deployments from a simple GUI.

## Requirements

- Single Go binary on a high number port.
- Minimal dependencies
- Vanilla HTML5, CSS3, and JavaScript
- All JavaScript in a single main.js
- All styles in a single style.css
- config via ini or yml
- Very basic black, white, and grey design. No frameworks.
- Login Page
- Login can map to an account defined in .env file
- Login can support MFA using gr-code totp
- Single Dashboard
- Button to Reload Caddy Webserver
- Dashboard page auto reloads every 5 minutes
- Option to view the Caddyfile
- Ability to add and remove domains in the Caddyfile
  - Add Domain
  - Ability to set file_server or reverse_proxy
  - file_server and reverse_proxy will have secure Caddyfile templates to append.
- Small window to show last 10 log lines from a log file defined in a config file
- Small widget to display CPU%, Memory%, and Available Disk Space (GB)
  - Updates every 5 minutes
- Small widget to show the status of the caddy service

## Caddyfile Snippet - Static Site

```shell
example.net {
        redir https://www.example.net{uri} permanent
}

www.example.net {
        root * /var/www/example-net
        file_server

        encode zstd gzip

        try_files {path} {path}.html {path}/index.html

        header {
                Strict-Transport-Security "max-age=31536000; includeSubDomains; preload"
                X-Content-Type-Options "nosniff"
                X-Frame-Options "DENY"
                Referrer-Policy "strict-origin-when-cross-origin"
        }

        @static {
                path *.css *.js *.png *.jpg *.jpeg *.gif *.svg *.ico *.woff *.woff2
        }
        header @static Cache-Control "public, max-age=31536000"

        @html {
                path *.html
        }
        header @html Cache-Control "public, max-age=300, must-revalidate"
}
```

## Caddyfile Snippet - Reverse Proxy

```shell
example.com, www.example.com {
	# Canonicalize www
	@www host www.example.com
	redir @www https://example.com{uri} permanent

	encode zstd gzip

	# Block common attack surface
	@blocked {
		path /xmlrpc.php /wp-config.php /readme.html /license.txt
		path_regexp uploads_php ^/wp-content/uploads/.*\.php$
		path /.git* /.env* /wp-content/debug.log
	}
	respond @blocked 403

	header {
		Strict-Transport-Security "max-age=31536000; includeSubDomains"
		X-Content-Type-Options "nosniff"
		X-Frame-Options "SAMEORIGIN"
		Referrer-Policy "strict-origin-when-cross-origin"
		Permissions-Policy "camera=(), microphone=(), geolocation=()"
		-Server
		-X-Powered-By
	}

	request_body {
		max_size 64MB
	}

	reverse_proxy wordpress:80 {
		# Caddy sets X-Forwarded-For/Proto/Host by default
		health_uri /wp-login.php
		health_interval 30s
		transport http {
			dial_timeout 5s
			response_header_timeout 60s
		}
	}

	log {
		output file /var/log/caddy/example.com.log
	}
}
```

## Running

First-time setup is automated by `./first_time_install.sh`. Run it as the service user, not root. It:

- builds the `falcon-ssm` binary if Go is installed, or uses a prebuilt one placed next to the script
- creates `.env` with a generated secret key
- checks the paths in `config.ini`
- installs `deploy/falcon-ssm.service` with `sudo` and enables it without starting it (`--no-systemd` skips this)

Then set the login account and start the service:

```shell
./falcon-ssm hash-password   # put the printed line in .env, and set ADMIN_USERNAME
./falcon-ssm check           # checks config.ini and .env
sudo systemctl start falcon-ssm
```

To build for a server from another machine, then copy `falcon-ssm` over:

```shell
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o falcon-ssm .
```

The binary contains the templates, CSS and JavaScript. It reads `config.ini` and `.env` from the working directory; `SSM_CONFIG` and `SSM_ENV_FILE` override those paths.

Settings live in `config.ini`. The app binds to loopback; proxy your manager subdomain to it from Caddy.

### Login bot check (optional)

The login page can require a [Cloudflare Turnstile](https://developers.cloudflare.com/turnstile/) check. It is off by default. To enable it:

1. In the Cloudflare dashboard, add your manager domain to the widget's allowed hostnames.
2. Set `site_key` and `hostnames` under `[turnstile]` in `config.ini`. `hostnames` lists where the login page is served, without ports (e.g. `manage.example.net`).
3. Set `TURNSTILE_SECRET` in `.env` to the widget's secret key, then restart the app.

The app refuses to start if `site_key` is set without `hostnames` or `TURNSTILE_SECRET`. Logins are rejected if the server cannot reach `challenges.cloudflare.com` over HTTPS; clear `site_key` and restart to turn the check off.

Host prerequisites for the unprivileged service user:

- Write access to the Caddyfile, `web_root`, and `backup_dir`.
- Passwordless sudo limited to `systemctl start|stop|reload caddy`.
- Managed sites are wrapped in `# BEGIN/END falcon-ssm` markers; nothing else in the Caddyfile is modified.
- Every Caddyfile change is backed up, validated with `caddy validate`, and rolled back on failure.

## Moving a host from the Python version

Do this on the host before you deploy the Go version. The Deploy workflow checks it first and stops, leaving the running service alone, if something is missing.

1. Get a password hash. On any machine with Go and this repo, run `go run . hash-password`.
2. In the host's `.env`, set `ADMIN_USERNAME` and replace the `ADMIN_PASSWORD_HASH` line with the printed one, including the single quotes. Hashes made for the Python version don't work.
3. In the host's `config.ini`, remove `method` and `admin_groups` from `[auth]`. PAM logins are no longer supported.
4. Run the Deploy workflow. It replaces the systemd unit and restarts the service. Everyone has to sign in again.
5. Once it works, delete the old `venv` directory.
