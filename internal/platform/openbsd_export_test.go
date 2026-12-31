package platform

// FailMarshalJournal makes the journal fail to encode with err, until the
// returned function is called.
func FailMarshalJournal(err error) (restore func()) {
	old := marshalJournal
	marshalJournal = func(any) ([]byte, error) { return nil, err }
	return func() { marshalJournal = old }
}
