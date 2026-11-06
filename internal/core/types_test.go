package core

import "testing"

func TestServiceIsWeb(t *testing.T) {
	web := func(mut func(*Service)) *Service {
		s := &Service{Source: Source{Type: SourceGit}, Port: 8080, Public: true}
		mut(s)
		return s
	}
	cases := []struct {
		name string
		svc  *Service
		want bool
	}{
		{"public git web service", web(func(*Service) {}), true},
		{"public image service", web(func(s *Service) { s.Source.Type = SourceImage }), true},
		{"database", web(func(s *Service) { s.Source.Type = SourceDatabase }), false},
		{"worker", web(func(s *Service) { s.Source.Type = SourceWorker }), false},
		{"port zero", web(func(s *Service) { s.Port = 0 }), false},
		{"not public", web(func(s *Service) { s.Public = false }), false},
		{"platform service", web(func(s *Service) { s.Platform = PlatformValkey }), false},
		{"platform D2", web(func(s *Service) { s.Platform = PlatformD2 }), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.svc.IsWeb(); got != tc.want {
				t.Fatalf("IsWeb() = %v, want %v", got, tc.want)
			}
		})
	}
}
