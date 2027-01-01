# Falcon Static Site Manager

Manage your Caddy Webserver and Static Website Deployments from a simple GUI.

## Requirements

- Single Go binary on a high number port.
- Minimal dependencies
- Vanilla HTML5, CSS3, and JavaScript
- All JavaScript in a single main.js
- All styles in a single style.css
- config via ini or yml
- Compact, square-cornered design. Color is used to show status and meaning. No frameworks.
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

Settings live in `config.ini`. The app only accepts a loopback address in `host`, so it always needs a proxy in front of it.

### Access over Tailscale

Use [Tailscale Serve](https://tailscale.com/kb/1242/tailscale-serve) so that only your tailnet can reach the dashboard. The host needs Tailscale, and the tailnet needs MagicDNS and HTTPS certificates turned on.

```shell
sudo tailscale serve --bg --https=8443 http://127.0.0.1:5210
tailscale serve status        # shows the address to open
```

Open `https://<host>.<tailnet>.ts.net:8443`. The setting survives reboots.

- **Keep port 8443.** On port 443, Tailscale can take the port on its own address before Caddy starts, and then Caddy can't start and your public sites go down.
- **Don't use `tailscale funnel`.** It puts the dashboard on the public internet.
- Everyone on the tailnet can reach the login page by default. Limit that with Tailscale access controls.
- The HTTPS certificate puts the machine's name in public certificate logs. The dashboard itself stays private.
- Login throttling still works per device, because Tailscale passes on each device's own address.

To move a host from a public manager domain:

1. Run the commands above, and sign in through the Tailscale address.
2. Remove the manager's site block from the Caddyfile by hand, then reload Caddy. Remove its DNS record too.
3. If you use the login bot check, add the `ts.net` name to the widget and to `hostnames`, or turn the check off.
4. From a device that is not on the tailnet, check that the old domain and `https://<public IP>:8443` don't show the dashboard.

To turn Tailscale access off: `sudo tailscale serve --https=8443 off`.

### Deploying sites from GitHub (optional)

A managed static site can have a GitHub repository. Its row on the dashboard then has a **Deploy** button, which fetches the newest commit, builds it and publishes the result. **Log** shows the last deployment.

Set it up once per host, as the service user:

1. Run `./first_time_install.sh` and add the sudoers line it prints for `falcon-ssm-build.service`. Sites without a build command don't need it. Then run `./deploy/check_sandbox.sh`, and use build commands only if it passes.
2. For private repositories, run `gh auth login`. Falcon-SSM uses that login to fetch. A fine-grained token with read-only access to the site repositories is the safest choice: put it in `.env` as `GH_TOKEN=...` instead of signing in.
3. Install the tools your sites need from system packages: `python3-venv` for Python generators, or `ruby-full`, `ruby-bundler` and `build-essential` for Jekyll. Builds can't see anything under `/home`, such as rbenv.

Then, for each site:

```shell
cp -n sites.ini.example sites.ini   # add a section named after the site's ID
./falcon-ssm check
sudo systemctl restart falcon-ssm
```

```ini
[blog-example-net]
repo = owner/blog
build = bundle exec jekyll build
output = _site
```

Good to know:

- Packages in `Gemfile` and `requirements.txt` are installed before the build command runs. Nothing is cached between builds.
- Without `build`, the files in `output` are published as they are.
- A deployment replaces all files of the site. If any step fails, the live site stays as it was. The replaced version is kept next to it, for example in `/var/www/.blog-example-net.previous`.
- The output needs an `index.html`. Hidden files are not published, except `.well-known`. Links in the output make the deployment fail.
- One deployment runs at a time, for at most 15 minutes. Git submodules and Git LFS are not supported.
- Give each site only one deployment method. Turn off any GitHub Actions deployment for it.

Builds run in `falcon-ssm-build.service` as a throwaway user. They can use the internet, but can't use `sudo`, read `.env`, the Caddyfile or the GitHub login, or reach services on this host or the tailnet.

### Login bot check (optional)

The login page can require a [Cloudflare Turnstile](https://developers.cloudflare.com/turnstile/) check. It is off by default. To enable it:

1. In the Cloudflare dashboard, add the name you open the dashboard on to the widget's allowed hostnames.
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

## Updating

On the host, as the service user:

```shell
cp config.ini .env ~/          # keep a copy of this host's settings
git pull
./first_time_install.sh        # rebuilds the binary and refreshes the systemd unit
./falcon-ssm check
sudo systemctl restart falcon-ssm
```

If the host has no Go, copy a prebuilt `falcon-ssm` into the directory before you run the installer. `config.ini` is tracked by git, so keep the host's values if git reports a conflict in it.

## Moving a host from the Python version

The Python service keeps running until the restart in step 5.

1. Copy `config.ini` and `.env` somewhere safe, then check out the Go version.
2. In `config.ini`, remove `method` and `admin_groups` from `[auth]`. PAM logins are no longer supported.
3. Run `./first_time_install.sh`. It builds the binary and replaces the Python systemd unit.
4. Run `./falcon-ssm hash-password`. In `.env`, set `ADMIN_USERNAME` and replace the `ADMIN_PASSWORD_HASH` line with the printed one, including the single quotes. Hashes made for the Python version don't work.
5. Run `./falcon-ssm check`. When it passes, run `sudo systemctl restart falcon-ssm`. Everyone has to sign in again.
6. Once it works, delete the old `venv` directory.

## License

Falcon-SSM is source-available under the [MIT License with the Commons Clause](LICENSE). You may use it to run your own servers, change it, and share it for free. You may not sell it, or charge others for hosting or supporting it.
