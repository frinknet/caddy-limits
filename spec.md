# caddy-limits


```caddyfile
limits {
	hitrate    <rate> [<burst>]
	maxconn    <n>
	probeban   <n> <window> <code>
	bodysize   <size>
	bandwidth  <rate> [<burst>]
}
```

