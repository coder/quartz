package quartz

// NewMockFromQuartz calls NewMock from package quartz, the package that quartz_test tests.
func NewMockFromQuartz(tb TestingT) *Mock {
	return NewMock(tb)
}
