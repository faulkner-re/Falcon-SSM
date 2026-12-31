# Falcon Static Site Manager

Manage your Caddy Webserver and Static Website Deployments from a simple GUI.

## Requirements

- Python Flask app on a high number port.
- Minimal dependencies
- Vanilla HTML5, CSS3, and JavaScript
- All JavaScript in a single main.js
- All styles in a single style.css
- config via ini or yml
- Compact, square-cornered design. Color is used to show status and meaning. No frameworks.
- Login Page
- Login can map to local PAM
- Login can map to an account defined in .env file
- Login can support MFA using gr-code totp
- Login method set in config file.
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

First-time setup (virtualenv, dependencies, `.env` with a generated secret key, host checks, and the systemd unit) is automated by `./first_time_install.sh`. Run it as the service user, not root. It renders `deploy/falcon-ssm.service`, installs it to `/etc/systemd/system/` with `sudo`, and enables it without starting it so you can review `config.ini` first (`sudo systemctl start falcon-ssm`). Pass `--no-systemd` to skip the unit. Manually, the equivalent is:

```shell
python3 -m venv venv && venv/bin/pip install -r requirements.txt
cp .env.example .env   # set SSM_SECRET_KEY; load it with systemd EnvironmentFile=
venv/bin/python app.py
```

Settings live in `config.ini`. The app binds to loopback; proxy your manager subdomain to it from Caddy.

### Login bot check (optional)

The login page can require a [Cloudflare Turnstile](https://developers.cloudflare.com/turnstile/) check. It is off by default. To enable it:

1. In the Cloudflare dashboard, add your manager domain to the widget's allowed hostnames.
2. Set `site_key` and `hostnames` under `[turnstile]` in `config.ini`. `hostnames` lists where the login page is served, without ports (e.g. `manage.example.net`).
3. Set `TURNSTILE_SECRET` in `.env` to the widget's secret key, then restart the app.

The app refuses to start if `site_key` is set without `hostnames` or `TURNSTILE_SECRET`. Logins are rejected if the server cannot reach `challenges.cloudflare.com` over HTTPS; clear `site_key` and restart to turn the check off.

Host prerequisites for the unprivileged service user:

- Write access to the Caddyfile, `web_root`, and `backup_dir`.
- Passwordless sudo limited to `systemctl start|stop|reload caddy`, and to `caddy validate` as the Caddy service user (`[caddy] caddy_user`). Validation opens the site log files, which only that user can write. Sudoers line for the latter (replace `ssm` with the service user):

  ```
  ssm ALL=(caddy) NOPASSWD: /usr/bin/caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile
  ```

- Managed sites are wrapped in `# BEGIN/END falcon-ssm` markers; nothing else in the Caddyfile is modified.
- Every Caddyfile change is backed up, validated with `caddy validate`, and rolled back on failure.

## License

Falcon-SSM is source-available under the [MIT License with the Commons Clause](LICENSE). You may use it to run your own servers, change it, and share it for free. You may not sell it, or charge others for hosting or supporting it.
