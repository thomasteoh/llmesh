# Services

This page makes the router, client and shim start at boot and restart after a crash, on Linux with systemd and on macOS with launchd. For containers, `restart: unless-stopped` in the compose files does this, provided the container engine itself starts at boot.

The examples assume binaries in `/usr/local/bin`, config in `/etc/llmesh` and, on Linux, a user called `llmesh`.

## systemd

1. Create the user and the config directory. The configs hold tokens, so only root and the service may read them.

    ```bash
    sudo useradd --system --home-dir /nonexistent --shell /usr/sbin/nologin llmesh
    sudo install -d -m 750 -o root -g llmesh /etc/llmesh
    sudo install -m 640 -o root -g llmesh router.yaml /etc/llmesh/router.yaml
    ```

2. Create `/etc/systemd/system/llmesh-router.service`:

    ```ini
    [Unit]
    Description=llmesh router
    After=network-online.target
    Wants=network-online.target

    [Service]
    ExecStart=/usr/local/bin/llmesh-router -config /etc/llmesh/router.yaml -state /var/lib/llmesh/state.db
    Restart=on-failure
    RestartSec=5
    User=llmesh
    Group=llmesh
    StateDirectory=llmesh
    StateDirectoryMode=0700
    NoNewPrivileges=true
    ProtectSystem=strict
    ProtectHome=true
    PrivateTmp=true

    [Install]
    WantedBy=multi-user.target
    ```

    `StateDirectory` makes systemd create `/var/lib/llmesh` for the service user and leaves it writable under `ProtectSystem=strict`.

3. Start it now and at boot:

    ```bash
    sudo systemctl daemon-reload
    sudo systemctl enable --now llmesh-router
    ```

4. Check it:

    ```bash
    systemctl status llmesh-router
    journalctl -u llmesh-router -n 20
    curl -s http://127.0.0.1:53002/health
    ```

### Client and shim

They store nothing, so they need no state directory. Install the config as `/etc/llmesh/client.yaml` and create `/etc/systemd/system/llmesh-client.service`:

```ini
[Unit]
Description=llmesh client
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/llmesh-client -config /etc/llmesh/client.yaml
Restart=always
RestartSec=5
TimeoutStopSec=90
User=llmesh
Group=llmesh
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
```

`TimeoutStopSec` must be longer than `shutdown_drain`, 60 seconds by default, so that running jobs can finish before systemd kills the process.

The client waits for a model server that is not up yet, so the unit needs no ordering against it.

For the shim, change the description and use `/usr/local/bin/llmesh-shim -config /etc/llmesh/shim.yaml`. Put the provider keys in a file and add it to `[Service]`:

```ini
EnvironmentFile=/etc/llmesh/shim.env
```

```bash
sudo install -m 600 -o root -g root /dev/null /etc/llmesh/shim.env
echo 'OPENAI_API_KEY=your-provider-key' | sudo tee /etc/llmesh/shim.env >/dev/null
```

systemd reads that file as root, so the service user needs no access to it. A command adapter runs under the same limits as the shim. Loosen `ProtectHome` and `ProtectSystem` if it reads or writes elsewhere.

## launchd

Create `/Library/LaunchDaemons/com.llmesh.client.plist`, owned by root:

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>com.llmesh.client</string>
    <key>ProgramArguments</key>
    <array>
        <string>/usr/local/bin/llmesh-client</string>
        <string>-config</string>
        <string>/etc/llmesh/client.yaml</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>ExitTimeOut</key>
    <integer>90</integer>
    <key>StandardOutPath</key>
    <string>/var/log/llmesh-client.log</string>
    <key>StandardErrorPath</key>
    <string>/var/log/llmesh-client.log</string>
</dict>
</plist>
```

`ExitTimeOut` is there for the same reason as `TimeoutStopSec`. launchd's own default is 20 seconds, which cuts the drain short.

A daemon in this directory runs as root unless the plist has a `UserName` key. Load it and check it:

```bash
sudo xattr -cr /usr/local/bin/llmesh-client
sudo launchctl bootstrap system /Library/LaunchDaemons/com.llmesh.client.plist
sudo launchctl print system/com.llmesh.client
tail /var/log/llmesh-client.log
```

To unload it, for example before replacing the binary:

```bash
sudo launchctl bootout system/com.llmesh.client
```

For the shim, change the label, binary, config and log paths and add the provider keys. The plist then holds a secret, so set its mode to 600:

```xml
    <key>EnvironmentVariables</key>
    <dict>
        <key>OPENAI_API_KEY</key>
        <string>your-provider-key</string>
    </dict>
```

For the router, use these arguments and create `/var/lib/llmesh` first. `ExitTimeOut` can be 40, since the router stops within 30 seconds.

```xml
    <array>
        <string>/usr/local/bin/llmesh-router</string>
        <string>-config</string>
        <string>/etc/llmesh/router.yaml</string>
        <string>-state</string>
        <string>/var/lib/llmesh/state.db</string>
    </array>
```
