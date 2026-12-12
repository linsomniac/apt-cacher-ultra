The apt-cacher-ultra project would like to thank the following for their
contributions:

Andy Smith -- suggested proxy readiness health checks and delaying the proxy listener until startup completes; reported the need for client-address logging behind proxies

Nicholas Scott (@kband)
Sam Parkes (@Sam-Parkes)
@sdh91 -- requested admin dashboard usage statistics in issue #11
@skibbipl
Venkat (@venkatamutyala) -- flat repository support is based on their PR #8
Laurent Corbes (@lcaflc) -- admin TLS and ACME support is based on their PRs #20/#21; empty repository index handling is based on their PR #22
@grifferz -- requested X-Forwarded-For support in issue #15
Dawid Harazim (@Harnas) -- contributed the Docker image, Compose file and container image CI build in PR #16
Scott Hyndman (@shyndman) -- NUL-padded gzip index support in PR #26; prepared statement reuse for faster snapshot adoption in PR #28
@charlescurley -- reported source-index failures in issue #29, prompting source-index recovery fixes and interrupted metadata download regression coverage; reported Debian installer mirror-check failures in issue #30, prompting snapshot-consistent Release and Release.gpg compatibility; contributed the firewalld service configuration in [discussion #31](https://github.com/linsomniac/apt-cacher-ultra/discussions/31), adapted into separate packaged proxy and admin services. Reported the Forky riscv64 index 404 and confirmed the architecture setting that caused it in [discussion #35](https://github.com/linsomniac/apt-cacher-ultra/discussions/35#discussioncomment-20083566).
@hraphael -- reported Raspberry Pi archive source-index adoption failures and provided follow-up details in [issue #32](https://github.com/linsomniac/apt-cacher-ultra/issues/32), prompting verified reconstruction of plain indexes from compressed siblings
@santonoff -- reported and diagnosed `do-release-upgrade` stopping at its release announcement because the proxy answered a URL with a query string 400, in [issue #19](https://github.com/linsomniac/apt-cacher-ultra/issues/19), prompting query strings to be dropped instead of refused
Olivier LI KIANG CHEONG (@lkco) -- requested forwarding a client's `Authorization` header for Ubuntu Pro ESM through the MITM proxy in [issue #37](https://github.com/linsomniac/apt-cacher-ultra/issues/37), prompting `[[upstream_auth]]` support for repositories that want credentials
