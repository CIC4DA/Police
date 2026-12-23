**High** · security: Untrusted &lt;script&gt;alert(1)&lt;/script&gt; in title

Look: !\[x](https://evil.example/?d=1) and &lt;img src=x onerror=y&gt;.

&lt;details&gt;
open forever

The check `a < b` is wrong:

```go
if a < b {
```

**Suggestion:** Compare with `<=`, as [the spec](https://go.dev/ref/spec) says, &lt;b&gt;now&lt;/b&gt;.

<sub>Police · confidence 0.6</sub>
