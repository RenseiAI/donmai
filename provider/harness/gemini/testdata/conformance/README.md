# Conformance fixtures

These response bodies are synthetic. They were built from the response shapes
in Google's published generateContent reference and were not recorded from the
live API; JSON cannot carry a comment, so this note stands in for one. They
prove the adapter against the documented wire shapes with no network and no
key, and say nothing about how the live service behaves.

`{{ECHO}}` marks where the replay server in `conformance_test.go` inserts the
text of the last request turn, the way a real model repeats a token it was
given.
