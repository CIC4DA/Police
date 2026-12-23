**High** · resource-leak: File is never closed

Open's file stays open when Decode fails, so each bad
request leaks a descriptor.

**Suggestion:** Add `defer f.Close()` after the error check.

<sub>Police · confidence 0.9</sub>
