Docker stays the default engine. Station stays experimental.

## Station is easier to set up

- Apps on Station can reach databases and other services on hosts that also run Docker. Docker's firewall blocked them, which showed up as connection timeouts. Rules you add yourself still decide first. `STATION_FORWARD=off` turns this off.
- `sudo relayd service enable-station` prepares an installed service for Station, which needs relayd to run as root. A deploy that fails for this reason now says so.
- `relay agent install` and `relay agent update` replace the files that the relayd service runs. Before, they could update a second copy that nothing used.

## Station builds are faster

- Downloaded packages and compiler caches (`RUN --mount=type=cache`) are kept between builds. Station used to start every build with empty ones. This also covers the builds Relay generates for Node, Next.js, Python, Go and Java.
- A build step may use three quarters of the server's memory, plus swap, instead of a fixed 2 GB. `RELAY_BUILD_MEMORY_LIMIT` changes this. A step that runs out of memory says so.
- The build log shows how long each slow step took.

## After you update

If Station apps are already running, update the Station daemon too. This interrupts them briefly:

```bash
sudo systemctl stop station && sudo systemctl restart relayd
```
