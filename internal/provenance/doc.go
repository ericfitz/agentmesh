// Package provenance is the payload, the envelope and the signing of a human
// message (ADR 0019 spec 2, section 4): the server signs what a human's message
// says and where it came from, and the signature rides with the message. It is a
// leaf: the standard library, internal/pki and go-jose only.
package provenance
