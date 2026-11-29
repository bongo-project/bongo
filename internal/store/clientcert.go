package store

// MaxClientCertificates caps the client certificates one account may register
// for web login (UserProfile.client_certificates). The check is made by the
// handler under the per-user lock; two nodes registering at once can overshoot
// by one, as for other per-user limits.
const MaxClientCertificates = 5
