package mteam

import "testing"

func TestSelectHitPrefersSeedersDiscountSizeThenID(t *testing.T) {
	cases := []struct {
		name string
		hits []Hit
		want string
	}{
		{
			name: "more seeders beats free discount",
			hits: []Hit{
				{ID: "free", Seeders: 3, Discount: "FREE", SizeBytes: 1},
				{ID: "popular", Seeders: 42, Discount: "", SizeBytes: 1},
			},
			want: "popular",
		},
		{
			name: "free beats half discount at equal seeders",
			hits: []Hit{
				{ID: "half", Seeders: 10, Discount: "PERCENT_50", SizeBytes: 1},
				{ID: "free", Seeders: 10, Discount: "FREE", SizeBytes: 1},
			},
			want: "free",
		},
		{
			name: "unknown discount ranks as no discount",
			hits: []Hit{
				{ID: "unknown", Seeders: 10, Discount: "MYSTERY", SizeBytes: 1},
				{ID: "half", Seeders: 10, Discount: "PERCENT_50", SizeBytes: 1},
			},
			want: "half",
		},
		{
			name: "larger size wins at equal seeders and discount",
			hits: []Hit{
				{ID: "small", Seeders: 10, Discount: "FREE", SizeBytes: 1024},
				{ID: "big", Seeders: 10, Discount: "FREE", SizeBytes: 8192},
			},
			want: "big",
		},
		{
			name: "id breaks full ties deterministically",
			hits: []Hit{
				{ID: "b", Seeders: 10, SizeBytes: 1024},
				{ID: "a", Seeders: 10, SizeBytes: 1024},
			},
			want: "a",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := SelectHit(tc.hits)
			if !ok || got.ID != tc.want {
				t.Fatalf("SelectHit = %q/%v, want %s", got.ID, ok, tc.want)
			}
		})
	}
	if _, ok := SelectHit(nil); ok {
		t.Error("SelectHit(nil) should not select a hit")
	}
}
