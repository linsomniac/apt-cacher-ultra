The apt-cacher-ultra project would like to thank the following for their
contributions:

Nicholas Scott (@kband)
Sam Parkes (@Sam-Parkes)
@sdh91
@charlescurley -- reported Debian installer mirror-check failures in issue #30, prompting snapshot-consistent Release and Release.gpg compatibility
@hraphael -- reported Raspberry Pi archive source-index adoption failures and provided follow-up details in [issue #32](https://github.com/linsomniac/apt-cacher-ultra/issues/32), prompting verified reconstruction of plain indexes from compressed siblings
@santonoff -- reported and diagnosed `do-release-upgrade` stopping at its release announcement because the proxy answered a URL with a query string 400, in [issue #19](https://github.com/linsomniac/apt-cacher-ultra/issues/19), prompting query strings to be dropped instead of refused
