package seed

// BuildWithoutPresentation is Build without the BE-283 presentation step:
// the plan a database seeded before BE-283 holds (TestBuild_PresentationAppendsOnly,
// TestSeedDemo_PresentationIdempotent).
func BuildWithoutPresentation(ref Reference, o Options) (*Plan, error) {
	if o.Seed == 0 {
		o.Seed = DefaultSeed
	}
	b := newBuilder(ref, o)
	if err := b.build(); err != nil {
		return nil, err
	}
	b.collectionAccount()
	return b.p, nil
}

// PlaceholderDocument is placeholderDocument.
var PlaceholderDocument = placeholderDocument

// TransferRows returns the conditional incoming transfer rows.
func (p *Plan) TransferRows() []Row { return p.transfers.rows }

// DocumentRows returns the conditional file and verification rows.
func (p *Plan) DocumentRows() []Row {
	var out []Row
	for _, d := range p.docs.items {
		out = append(out, d.file, d.edu)
	}
	return out
}
