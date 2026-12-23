# Docker and Station running across

Medians of 5 repetitions. The difference is Station relative to Docker with a 95% interval. "Equivalent" means below 3% or not distinguishable.

## Direct to the app container

### Requests/s

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 2924 | 2967 | +1% (-2 to +5) | equivalent |
| static_page | 10 | 22736 | 22052 | +4% (-5 to +13) | unclear |
| static_page | 25 | 26797 | 27485 | +3% (-4 to +10) | unclear |
| static_page | 50 | 26911 | 27170 | +5% (-5 to +15) | unclear |
| static_page | 100 | 27456 | 29021 | +5% (+3 to +7) | Station |
| health_db | 25 | 2203 | 2368 | +14% (-0 to +29) | unclear |

### P50 latency, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 0.328 | 0.322 | -2% (-4 to +1) | equivalent |
| static_page | 10 | 0.369 | 0.375 | -3% (-9 to +3) | unclear |
| static_page | 25 | 0.747 | 0.731 | -3% (-7 to +1) | equivalent |
| static_page | 50 | 1.39 | 1.34 | -5% (-14 to +6) | unclear |
| static_page | 100 | 2.56 | 2.47 | -2% (-6 to +2) | equivalent |
| health_db | 25 | 2.39 | 1.22 | -34% (-57 to +2) | unclear |

### P99 latency, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 0.566 | 0.582 | +1% (-6 to +8) | equivalent |
| static_page | 10 | 1.52 | 1.62 | -6% (-23 to +15) | unclear |
| static_page | 25 | 3.66 | 3.62 | +0% (-10 to +12) | unclear |
| static_page | 50 | 7.78 | 7.72 | -3% (-10 to +5) | unclear |
| static_page | 100 | 16.27 | 15.28 | -8% (-11 to -6) | Station |
| health_db | 25 | 70.66 | 67.21 | -4% (-13 to +7) | unclear |

### Server CPU per 1,000 requests, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 333.9 | 330.1 | -2% (-5 to +1) | equivalent |
| static_page | 10 | 142.5 | 146.3 | -4% (-11 to +4) | unclear |
| static_page | 25 | 137.5 | 135.0 | -3% (-9 to +3) | unclear |
| static_page | 50 | 139.4 | 138.0 | -5% (-14 to +5) | unclear |
| static_page | 100 | 140.3 | 130.8 | -6% (-7 to -4) | Station |
| health_db | 25 | 1723 | 1564 | -12% (-24 to +1) | unclear |

## Full route, session mode: Caddy, edge proxy, relayd, app

### Requests/s

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 433.5 | 588.9 | +43% (+24 to +64) | Station |
| static_page | 10 | 1634 | 2809 | +75% (+59 to +92) | Station |
| static_page | 25 | 1963 | 3226 | +72% (+59 to +87) | Station |
| static_page | 50 | 2120 | 3776 | +76% (+57 to +97) | Station |
| static_page | 100 | 2167 | 3920 | +77% (+63 to +92) | Station |
| profile | 1 | 369.4 | 471.2 | +26% (+12 to +41) | Station |
| profile | 10 | 519.7 | 717.0 | +32% (-3 to +78) | unclear |
| profile | 25 | 491.8 | 591.5 | +22% (+7 to +39) | Station |
| profile | 50 | 453.0 | 557.9 | +27% (+19 to +36) | Station |
| profile | 100 | 449.6 | 570.4 | +30% (+16 to +44) | Station |
| profile | 200 | 444.3 | 526.4 | +18% (+4 to +36) | Station |
| health_db | 25 | 742.4 | 973.6 | +36% (+28 to +45) | Station |
| script_40k | 25 | 1695 | 2815 | +75% (+61 to +91) | Station |
| download_35m | 4 | 6.57 | 25.96 | +199% (+72 to +421) | Station |

### P50 latency, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 2.20 | 1.57 | -31% (-39 to -21) | Station |
| static_page | 10 | 5.67 | 3.23 | -44% (-48 to -40) | Station |
| static_page | 25 | 11.84 | 6.94 | -43% (-47 to -39) | Station |
| static_page | 50 | 21.82 | 12.34 | -43% (-48 to -38) | Station |
| static_page | 100 | 42.33 | 23.20 | -44% (-49 to -38) | Station |
| profile | 1 | 2.43 | 1.91 | -21% (-28 to -13) | Station |
| profile | 10 | 12.98 | 8.17 | -32% (-48 to -12) | Station |
| profile | 25 | 27.68 | 22.17 | -25% (-44 to -0) | Station |
| profile | 50 | 59.86 | 33.77 | -42% (-54 to -26) | Station |
| profile | 100 | 71.08 | 43.25 | -42% (-59 to -16) | Station |
| profile | 200 | 66.31 | 40.75 | -40% (-58 to -15) | Station |
| health_db | 25 | 20.24 | 13.53 | -36% (-44 to -27) | Station |
| script_40k | 25 | 13.44 | 8.22 | -43% (-48 to -39) | Station |
| download_35m | 4 | 307.5 | 137.1 | -46% (-62 to -23) | Station |

### P99 latency, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 4.18 | 3.52 | -24% (-40 to -4) | Station |
| static_page | 10 | 13.70 | 8.91 | -36% (-47 to -24) | Station |
| static_page | 25 | 29.16 | 19.13 | -38% (-46 to -28) | Station |
| static_page | 50 | 52.40 | 29.30 | -42% (-54 to -27) | Station |
| static_page | 100 | 98.92 | 59.82 | -40% (-45 to -34) | Station |
| profile | 1 | 4.50 | 4.16 | -24% (-46 to +5) | unclear |
| profile | 10 | 51.51 | 43.56 | -22% (-55 to +38) | unclear |
| profile | 25 | 138.3 | 120.7 | -7% (-48 to +69) | unclear |
| profile | 50 | 317.9 | 260.2 | -16% (-27 to -3) | Station |
| profile | 100 | 606.1 | 548.1 | -5% (-23 to +17) | unclear |
| profile | 200 | 1047 | 929.1 | -9% (-28 to +17) | unclear |
| health_db | 25 | 98.33 | 84.90 | -23% (-38 to -4) | Station |
| script_40k | 25 | 35.10 | 21.31 | -40% (-49 to -29) | Station |
| download_35m | 4 | 764.6 | 221.1 | -73% (-85 to -54) | Station |

### Server CPU per 1,000 requests, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 4103 | 2569 | -40% (-49 to -31) | Station |
| static_page | 10 | 2146 | 1189 | -45% (-50 to -40) | Station |
| static_page | 25 | 1842 | 1057 | -45% (-50 to -40) | Station |
| static_page | 50 | 1739 | 916.8 | -46% (-52 to -40) | Station |
| static_page | 100 | 1716 | 939.6 | -46% (-50 to -41) | Station |
| profile | 1 | 4485 | 3059 | -32% (-39 to -25) | Station |
| profile | 10 | 7178 | 5192 | -24% (-44 to +2) | unclear |
| profile | 25 | 7880 | 6493 | -18% (-28 to -7) | Station |
| profile | 50 | 8587 | 6879 | -22% (-27 to -17) | Station |
| profile | 100 | 8599 | 6809 | -23% (-31 to -14) | Station |
| profile | 200 | 8792 | 7406 | -16% (-26 to -4) | Station |
| health_db | 25 | 5120 | 3940 | -27% (-32 to -21) | Station |
| script_40k | 25 | 2162 | 1216 | -46% (-51 to -41) | Station |
| download_35m | 4 | 356180 | 142644 | -56% (-67 to -42) | Station |

## Edge proxy to app, edge mode, no relayd

### Requests/s

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 1398 | 1577 | +13% (+7 to +19) | Station |
| static_page | 10 | 4276 | 9000 | +125% (+107 to +143) | Station |
| static_page | 25 | 4849 | 10476 | +120% (+84 to +162) | Station |
| static_page | 50 | 4895 | 11357 | +131% (+110 to +154) | Station |
| static_page | 100 | 5193 | 11449 | +123% (+99 to +149) | Station |
| profile | 1 | 888.4 | 948.2 | +6% (-2 to +15) | unclear |
| profile | 10 | 832.9 | 1068 | +31% (+15 to +50) | Station |
| profile | 25 | 756.3 | 956.5 | +27% (+13 to +43) | Station |
| profile | 50 | 688.8 | 978.8 | +39% (+28 to +50) | Station |
| profile | 100 | 642.0 | 883.3 | +34% (+19 to +50) | Station |
| profile | 200 | 539.1 | 705.3 | +28% (+10 to +49) | Station |
| health_db | 25 | 888.6 | 1338 | +50% (+34 to +67) | Station |
| script_40k | 25 | 3571 | 9207 | +151% (+119 to +189) | Station |
| download_35m | 4 | 11.67 | 69.72 | +561% (+150 to +1644) | Station |

### P50 latency, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 0.673 | 0.617 | -10% (-13 to -6) | Station |
| static_page | 10 | 2.08 | 0.910 | -58% (-61 to -54) | Station |
| static_page | 25 | 4.63 | 1.87 | -58% (-65 to -51) | Station |
| static_page | 50 | 9.26 | 3.59 | -61% (-63 to -57) | Station |
| static_page | 100 | 18.17 | 7.43 | -59% (-63 to -54) | Station |
| profile | 1 | 1.07 | 1.02 | -5% (-8 to -1) | Station |
| profile | 10 | 6.17 | 4.42 | -30% (-38 to -22) | Station |
| profile | 25 | 15.01 | 10.28 | -34% (-41 to -26) | Station |
| profile | 50 | 27.17 | 15.06 | -47% (-54 to -38) | Station |
| profile | 100 | 32.27 | 15.20 | -48% (-69 to -15) | Station |
| profile | 200 | 33.61 | 14.72 | -53% (-69 to -28) | Station |
| health_db | 25 | 12.31 | 6.05 | -54% (-59 to -48) | Station |
| script_40k | 25 | 6.39 | 2.25 | -64% (-68 to -59) | Station |
| download_35m | 4 | 198.6 | 54.99 | -77% (-92 to -32) | Station |

### P99 latency, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 1.22 | 0.999 | -19% (-28 to -10) | Station |
| static_page | 10 | 7.36 | 3.80 | -48% (-55 to -41) | Station |
| static_page | 25 | 15.26 | 9.81 | -44% (-53 to -33) | Station |
| static_page | 50 | 28.70 | 15.86 | -46% (-53 to -37) | Station |
| static_page | 100 | 46.47 | 27.21 | -40% (-48 to -31) | Station |
| profile | 1 | 1.87 | 1.75 | -10% (-34 to +24) | unclear |
| profile | 10 | 41.30 | 36.80 | -14% (-22 to -6) | Station |
| profile | 25 | 109.0 | 101.0 | -9% (-25 to +9) | unclear |
| profile | 50 | 239.2 | 202.8 | -4% (-27 to +28) | unclear |
| profile | 100 | 492.8 | 431.9 | -10% (-30 to +15) | unclear |
| profile | 200 | 896.7 | 894.3 | -1% (-14 to +15) | unclear |
| health_db | 25 | 106.0 | 85.34 | -21% (-36 to -3) | Station |
| script_40k | 25 | 20.09 | 10.11 | -46% (-57 to -32) | Station |
| download_35m | 4 | 516.8 | 79.38 | -84% (-92 to -66) | Station |

### Server CPU per 1,000 requests, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 1453 | 890.9 | -38% (-41 to -35) | Station |
| static_page | 10 | 837.6 | 363.7 | -59% (-62 to -55) | Station |
| static_page | 25 | 772.7 | 332.2 | -57% (-64 to -49) | Station |
| static_page | 50 | 760.4 | 314.0 | -59% (-62 to -55) | Station |
| static_page | 100 | 730.5 | 322.3 | -56% (-61 to -51) | Station |
| profile | 1 | 1967 | 1404 | -29% (-35 to -23) | Station |
| profile | 10 | 4440 | 3494 | -23% (-33 to -13) | Station |
| profile | 25 | 5119 | 4072 | -21% (-30 to -11) | Station |
| profile | 50 | 5742 | 4003 | -28% (-33 to -22) | Station |
| profile | 100 | 6139 | 4464 | -25% (-33 to -16) | Station |
| profile | 200 | 7299 | 5593 | -22% (-33 to -9) | Station |
| health_db | 25 | 4309 | 2882 | -33% (-40 to -25) | Station |
| script_40k | 25 | 1038 | 371.5 | -63% (-68 to -57) | Station |
| download_35m | 4 | 218821 | 46071 | -76% (-85 to -62) | Station |

## Full route, edge mode: Caddy, edge proxy, app

### Requests/s

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 856.2 | 937.0 | +7% (+1 to +13) | Station |
| static_page | 10 | 2638 | 4802 | +81% (+58 to +107) | Station |
| static_page | 25 | 2948 | 5368 | +77% (+58 to +99) | Station |
| static_page | 50 | 3108 | 5129 | +69% (+32 to +116) | Station |
| static_page | 100 | 3024 | 5559 | +83% (+57 to +112) | Station |
| profile | 1 | 600.6 | 634.4 | +12% (+1 to +23) | Station |
| profile | 10 | 655.2 | 789.0 | +23% (+10 to +38) | Station |
| profile | 25 | 615.2 | 765.2 | +21% (+13 to +29) | Station |
| profile | 50 | 574.2 | 751.2 | +28% (+11 to +48) | Station |
| profile | 100 | 517.1 | 677.9 | +25% (+13 to +40) | Station |
| profile | 200 | 465.4 | 594.7 | +32% (+19 to +46) | Station |
| health_db | 25 | 757.0 | 1132 | +45% (+26 to +66) | Station |
| script_40k | 25 | 2191 | 4383 | +97% (+68 to +131) | Station |
| download_35m | 4 | 14.19 | 32.88 | +159% (+116 to +211) | Station |

### P50 latency, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 1.10 | 1.02 | -5% (-9 to -1) | Station |
| static_page | 10 | 3.44 | 1.84 | -47% (-53 to -40) | Station |
| static_page | 25 | 7.25 | 4.05 | -44% (-48 to -39) | Station |
| static_page | 50 | 14.55 | 8.90 | -41% (-54 to -26) | Station |
| static_page | 100 | 29.61 | 16.27 | -45% (-51 to -38) | Station |
| profile | 1 | 1.57 | 1.48 | -12% (-20 to -2) | Station |
| profile | 10 | 8.98 | 6.85 | -26% (-35 to -15) | Station |
| profile | 25 | 21.73 | 14.97 | -33% (-41 to -24) | Station |
| profile | 50 | 41.55 | 22.46 | -45% (-57 to -30) | Station |
| profile | 100 | 56.22 | 26.56 | -52% (-61 to -41) | Station |
| profile | 200 | 54.76 | 25.27 | -57% (-71 to -36) | Station |
| health_db | 25 | 19.00 | 8.74 | -54% (-64 to -42) | Station |
| script_40k | 25 | 10.34 | 5.12 | -49% (-54 to -44) | Station |
| download_35m | 4 | 210.5 | 114.2 | -46% (-50 to -42) | Station |

### P99 latency, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 2.33 | 1.95 | -11% (-21 to +1) | unclear |
| static_page | 10 | 9.52 | 6.32 | -36% (-48 to -22) | Station |
| static_page | 25 | 25.78 | 13.77 | -42% (-57 to -22) | Station |
| static_page | 50 | 43.46 | 26.46 | -36% (-56 to -7) | Station |
| static_page | 100 | 88.48 | 46.68 | -46% (-57 to -33) | Station |
| profile | 1 | 3.08 | 2.81 | -7% (-23 to +12) | unclear |
| profile | 10 | 47.43 | 42.11 | -11% (-25 to +6) | unclear |
| profile | 25 | 117.6 | 115.1 | -4% (-13 to +6) | unclear |
| profile | 50 | 257.5 | 238.4 | -5% (-19 to +11) | unclear |
| profile | 100 | 494.3 | 511.3 | -6% (-25 to +18) | unclear |
| profile | 200 | 1125 | 784.0 | -22% (-35 to -6) | Station |
| health_db | 25 | 99.03 | 80.33 | -22% (-41 to +2) | unclear |
| script_40k | 25 | 30.09 | 15.84 | -51% (-69 to -23) | Station |
| download_35m | 4 | 464.7 | 168.6 | -67% (-76 to -55) | Station |

### Server CPU per 1,000 requests, ms

| Request | Connections | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| static_page | 1 | 2235 | 1578 | -28% (-30 to -25) | Station |
| static_page | 10 | 1298 | 691.5 | -47% (-54 to -39) | Station |
| static_page | 25 | 1219 | 627.7 | -46% (-53 to -40) | Station |
| static_page | 50 | 1199 | 703.6 | -44% (-56 to -27) | Station |
| static_page | 100 | 1237 | 658.2 | -47% (-54 to -38) | Station |
| profile | 1 | 2869 | 2154 | -28% (-35 to -20) | Station |
| profile | 10 | 5687 | 4746 | -19% (-28 to -8) | Station |
| profile | 25 | 6291 | 5058 | -17% (-23 to -12) | Station |
| profile | 50 | 6746 | 5142 | -22% (-32 to -10) | Station |
| profile | 100 | 7515 | 5782 | -20% (-28 to -12) | Station |
| profile | 200 | 8433 | 6556 | -24% (-31 to -16) | Station |
| health_db | 25 | 5050 | 3413 | -31% (-40 to -21) | Station |
| script_40k | 25 | 1667 | 804.3 | -52% (-59 to -43) | Station |
| download_35m | 4 | 272382 | 112255 | -61% (-65 to -57) | Station |

## WebSocket and signalling

| Measurement | Route | Docker | Station | Station vs Docker | Better |
|---|---:|---:|---:|---:|---|
| WebSocket upgrade P50, ms | session full | 14.79 | 11.90 | -20% (-40 to +8) | unclear |
| Message round trip P50, ms | session full | 2.16 | 1.97 | -10% (-14 to -6) | Station |
| Message round trip P99, ms | session full | 3.70 | 2.85 | -12% (-26 to +4) | unclear |
| Ping round trip P50, ms | session full | 0.853 | 0.723 | -15% (-21 to -8) | Station |
| WebSocket upgrade P50, ms | edge edge | 1.96 | 2.39 | +24% (-10 to +72) | unclear |
| Message round trip P50, ms | edge edge | 1.05 | 1.13 | +5% (+1 to +9) | Docker |
| Message round trip P99, ms | edge edge | 1.77 | 1.98 | +19% (-15 to +65) | unclear |
| Ping round trip P50, ms | edge edge | 0.349 | 0.378 | +8% (+5 to +11) | Docker |
| WebSocket upgrade P50, ms | edge full | 9.52 | 7.57 | -16% (-27 to -4) | Station |
| Message round trip P50, ms | edge full | 1.53 | 1.63 | +8% (+1 to +15) | Docker |
| Message round trip P99, ms | edge full | 2.44 | 2.70 | +10% (+1 to +20) | Docker |
| Ping round trip P50, ms | edge full | 0.525 | 0.555 | +7% (+2 to +13) | Docker |

## Idle sockets

| Sockets | Route | Open Docker | Open Station | Engine and relayd KB per socket, Docker | Station | Connects/s Docker | Station |
|---|---:|---:|---:|---:|---:|---:|---|

## Idle

| Component | Docker MB | Station MB | Docker CPU % | Station CPU % |
|---|---:|---:|---:|---|
| app | 13.63 | 10.94 | 0.02 | 0.03 |
| database | 36.08 | 36.39 | 0.04 | 0.04 |
| edge_proxy | 9.50 | 5.38 | 0.01 | 0.00 |
| engine_daemon | 139.96 | 5.80 | 0.70 | 0.00 |
| port_proxy | 12.06 | 0.00 | 0.00 | 0.00 |
| relayd | 43.50 | 43.50 | 1.13 | 1.13 |
| caddy | 52.45 | 52.45 | 0.01 | 0.01 |

## Restart and deploy through relayd

| Operation | Docker ms | Station ms | Station vs Docker | Better |
|---|---:|---:|---:|---|
| restart | 1054 | 381.1 | -66% (-71 to -60) | Station |
| stop_start | 1512 | 447.8 | -70% (-72 to -67) | Station |
| redeploy | 6426 | 1122 | -76% (-93 to -24) | Station |
| rebuild | 37015 | 26899 | -28% (-30 to -26) | Station |

| Requests failed during it, all repetitions | Docker | Station |
|---|---:|---|
| restart | 0 of 4000 | 0 of 4000 |
| stop_start | 1239 of 4000 | 236 of 4000 |
| redeploy | 0 of 4000 | 0 of 4000 |
| rebuild | 0 of 30000 | 0 of 30000 |

## Errors

| Engine | Requests | Failed | Scenario failures |
|---|---:|---:|---|
| docker | 1702129 | 326 | 0 |
| station | 2264216 | 607 | 0 |

Spread of requests/s between repetitions (coefficient of variation): median 11.5%, worst 51.5%.

Both engines: binary identical, database version identical, database settings identical, rows identical, memory max identical, cpu max identical, pids max identical, cpus identical, seccomp identical, storage identical.
